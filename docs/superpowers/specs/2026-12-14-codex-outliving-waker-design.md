# Outliving Codex waker: design

Issue: #82. Status: draft for Eric, 2026-12-14. **Human decision (Eric,
2026-12-14):** #82 gets a spec now; implementation waits for his approval.
Nothing below is decided until Eric answers the seven decisions. Follows #77:
ADR 0038, `2026-12-12-codex-wake-bridge-design.md` ("the bridge spec") and
`2026-12-12-codex-wake-spike-findings.md` ("findings").

## Intent

The #77 bridge lives in each Codex thread's `agentbus mcp` process, which
exits when the app-server daemon unloads the thread, about 60 s after the
last client leaves (findings, Live check step 4). The identity then has no
live session row and its messages wait for the next session (bridge spec
decision 5). This design lets another agentbus process run `codex queue
--resume` for it. Every such wake is headless, reloads the thread
(SessionStart, about 11 s, Finding 12) and runs a turn under the thread's
stored model, sandbox and approval policy with no human present. Most
decisions below are therefore about limits.

## Facts this design rests on

- `EndSessions` deletes the session row when the MCP server stops.
  `session_bindings` keeps key-to-name for `cursor_idle_hours` but has no
  harness column. Nothing durable marks an offline identity as a Codex thread
  the daemon hosted (`internal/bus/sessions.go`, `schema.go`).
- `Bus.Wait` is read-only and needs `as` to be subscribed, not registered by
  the caller (`internal/bus/wait.go`): another process can watch an offline
  identity.
- The bridge's loop guard and one-wake-per-idle state are in memory and die
  with each unload (`internal/codexwake/bridge.go`).
- `main.go` has no send command. A wakeable message is written by a live
  `agentbus mcp` or the TUI (and the upgrade coordinator).
- A schema-17 build opens a database with a higher `user_version` while
  `min_compatible_schema` stays 17 (`internal/bus/bus.go`, case `uv >
  schemaVersion`): an additive schema 18 needs no coordinated drain.
- `leases` holds a ranked, exclusive lease that MCP servers and the TUI
  already compete for (ADR 0034).
- **Decision 7's open check, from help text only (CLI 0.177.4, 2026-12-14):**
  `codex` and `codex resume` take `--no-daemon`, "Run without the shared
  background server, even if it is already running"; `codex app-server
  --listen` defaults to `stdio://`; `codex exec resume` exists. Codex can
  host a thread outside the daemon, so `notLoaded` does not prove a thread is
  unhosted. What the daemon does when it then resumes one was not observed
  (live check 1).

## Build or adopt

A launchd user agent or systemd user unit would keep a process alive across
logins, but nothing needs that: a message to wake for appears only while an
`agentbus mcp` or TUI is running. It would add what ADR 0037 says agentbus
lacks ("Agentbus has no daemon"): a plist and a unit to install, remove and
restart on every upgrade. Codex itself: `codex queue --resume` already
reloads and runs a thread, and this design adopts it. `codex features list`
0.177.4 shows `wake_on_agent_messages`, `agent_message_board` and
`agent_message_board_mcp` as "under development, false"; none was run, so
what they do is unknown, and they are worth watching as a replacement.
**Recommendation: build no service.** Adopt `codex queue --resume` and the
existing lease, and add one goroutine to processes that already run.

## Decisions for Eric

All open. "Recommend" is the architect's view.

1. **Is a closed Codex thread woken at all, and by default?**
   - A. Off by default; machine key `codex_wake_unloaded` (default false).
   - B. On whenever `codex_wake` is true.
   - C. Per identity: `agentbus standby -as <name>`, a marker like park.
   - No other harness wakes a closed session; B makes every quit Codex thread
     reachable by any peer; C adds a command and a file. **Recommend A.**
2. **Where the waker runs (process lifecycle).**
   - A. A goroutine in whichever live `agentbus mcp` or TUI holds a new
     `codex-wake` lease. No new process, install step or pidfile, and its
     host is already counted by the upgrade drain. Gap: with no agentbus
     process alive (the sender quit right after sending) nothing is woken
     until one starts.
   - B. A detached `agentbus codex-waker`, spawned on demand, single instance
     by lock file. Closes the gap; needs a pidfile, orphan cleanup, its own
     drain exit and `upgrade --status` visibility (the costs of the bridge
     spec's approach 2).
   - C. An installed launchd or systemd user service. Survives logout;
     reverses #77 decision 2 and the "no new long-lived process, file or
     install step" constraint, changes `install`/`uninstall` (ADR 0029), and
     wakes backlog at login.
   - **Recommend A.**
3. **Revisit #77 decision 7 (never fire at a thread the daemon does not list
   as loaded), now that another host is known to be possible.**
   - A. Fire only when agentbus sees no other host: no live session row for
     the name or the key, and no unexpired `hook_handoffs` row for the key
     whose harness process is alive. Residual: a host that ran no
     SessionStart hook is invisible.
   - B. Build nothing until live check 1 shows Codex refuses or tolerates a
     second host.
   - C. Fire on `notLoaded` alone and document the risk.
   - **Recommend:** run live check 1 first, then A.
4. **Which messages wake a closed thread.**
   - A. DMs only.
   - B. The loaded bridge's rule: channels, tags and DMs (parked: DMs).
   - B lets channel chatter start unattended turns. **Recommend A.**
5. **Standby window after the thread was last used by a human.**
   - A. Fixed, default 24 h, key `codex_wake_unloaded_hours`.
   - B. Until the session binding is pruned (`cursor_idle_hours`).
   - C. None; only the #84 cap.
   - Without a bound, the first agentbus process after a reboot resurrects
     threads for days-old messages. **Recommend A.**
6. **Where the target record lives.**
   - A. A new table, schema 18, additive; `min_compatible_schema` stays 17.
   - B. Files under the data directory, like park; no schema change.
   - C. New columns on `session_bindings`.
   - Firing needs a compare-and-set shared across processes and #84 needs a
     counter both wakers update; files give neither. **Recommend A.**
7. **Order with #84 (headless wake cap).**
   - A. #84 lands first; this waker uses its durable counter.
   - B. One plan builds both.
   - C. #82 ships with its own fixed cap and adopts #84 later.
   - Without a cap, #82 removes the "less than a minute apart" condition
     that limits today's renewal loop. **Recommend A.**

## Proposed design (assuming every recommendation)

### Target record

Table `codex_wake_targets`, one row per identity: `sender`, `thread_id`,
`socket_path`, `human_seen_at`, `last_wake_at`, `wakes_unanswered`, `off`.

- Written only by the #77 bridge, in the process that owns the identity,
  once the daemon lists its thread as loaded. No peer or message supplies a
  thread id.
- `human_seen_at` is set at creation and whenever a bridge starts later than
  the grace after `last_wake_at` (a reload the waker did not cause), so wakes
  cannot renew the window. #84 may supply a better "last human turn" signal.
- A successful `receive` by the identity zeroes `wakes_unanswered` (the
  server already calls `wakeManager.received`).
- Deleted on rename, on a register under another key or by a non-Codex
  client, by `agentbus reset`, and by the maintenance tick once the window
  has passed or the binding is gone.

### Who is woken (the new rule)

Today: "An identity with no live session row isn't woken." New: the lease
holder wakes an identity when all of these hold.

1. `codex_wake` and `codex_wake_unloaded` are true in the holder's config,
   and the OS is not Windows.
2. A target row exists with `off` 0; `thread_id` passes `ValidThreadID`;
   `session_bindings` still maps it to that sender; `socket_path` equals the
   socket the holder resolved itself.
3. No live session row holds the name or the key (if one does, the
   in-process bridge has the job).
4. The host check of decision 3 passes.
5. The daemon reports the thread not loaded, or loaded and `idle` (reloaded,
   or reopened by a human, with the agent not yet registered; the daemon is
   then provably the host). Never `active`, `systemError` or an unknown
   status. *(My call: say if the loaded case should stay out.)*
6. An unreceived DM for it exists (decision 4) that is not its own and not
   from the coordinator `agentbus-upgrade`: ADR 0037 ruling 6 leaves a final
   DM for participants that left, and it must not reload a thread.
7. `now - human_seen_at` is inside the window (decision 5).
8. The #84 cap is not used up, `wakes_unanswered` is under 3, and
   `last_wake_at` is older than the grace.
9. The drain phase is `none`.

### The waker

- Competing for the `codex-wake` lease: `agentbus mcp` and TUI processes,
  not on Windows, that pass the bridge's probes (a `codex` with `queue`, a
  daemon socket). Ranking and release follow ADR 0034.
- The holder checks targets every few seconds and opens one read-only daemon
  connection only while a target has a qualifying message (`initialize`,
  `thread/loaded/list`, `thread/read`, nothing else).
- Firing is one conditional update: set `last_wake_at` and increment
  `wakes_unanswered` where `last_wake_at` still has the value read. Only the
  process whose update changed the row runs the command.
- Command, refusals, timeout and exit-code table are the bridge's: `codex
  queue --thread=<id> --message=<text> --resume`. The text is the wake head
  without the status nudge, which an offline agent would always get *(my
  call)*; `agentbus unpark` already ignores that text, so a park survives.
- The reload runs SessionStart, the agent registers with its key and a new
  in-process bridge starts; the live row then fails rule 3 and the waker
  steps back. No register within the grace (builder's call, about 60 s)
  leaves the wake counted as unanswered.
- Three exit-1 results in a row (the thread was deleted, say) set `off`;
  the thread's next bridge clears it.

### #84 cap

Every wake of an unloaded thread is headless and counts against the #84
cap; the waker never resets it. #84's design
(`2026-12-14-codex-headless-wake-cap-design.md`, written in parallel and not
in the tree as of this commit) must keep its counter in the database, per
identity, where the bridge and this waker both update it: a per-process
counter restarts at zero on every reload. This spec sets no cap value.

### Upgrade drain

- No fire while `upgrade_drain.phase` is `draining` or `final`.
  `DrainSilencesStop` does not cover this: in `draining` it is true only for
  a participant that replied ready, and `register` admits only participants
  (ADR 0037), so a wake would start an agent the drain is stopping or one
  that cannot register.
- The waker is a goroutine of a process the drain already ends (ADR 0037
  ruling 7). It owns no session row, participant row or pidfile, so it cannot
  hold a drain open and `upgrade --status` is unchanged. A `codex queue`
  child is killed with its host, as today.
- Afterwards the new build takes the lease (version ranks first). Schema 18
  is additive: an old `agentbus mcp` runs on, writes no target row and never
  competes.

### Second run, overlap, leftovers

- **Second run.** State is in the row: a restarted holder that finds
  `last_wake_at` inside the grace treats the wake as in flight.
- **Holder dies between the update and the command.** That wake is skipped;
  the next holder fires after the grace if the DM is still unreceived.
- **Two wakers.** The lease, then the conditional update. Rule 3 separates
  the waker from the in-process bridge.
- **A human reopens the thread as the waker fires.** The message runs as its
  own turn (Findings 10 and 11): one extra turn, as #77 accepts.
- **Leftovers.** A timed-out command or failed resume may leave an item in
  Codex's queue store, which the waker never reads or cleans. Each such fire
  counts as unanswered, so at most three pile up. Whether they run at the
  next load is live check 2.
- **Crash or reboot.** A valid row and an expired lease remain; nothing to
  clean, and the window bounds old rows.

### Platforms

macOS is the live-check target. Linux runs the same code with no service
manager; like #77 it has no live check yet. Windows: compiled, never competes
for the lease (no daemon socket support).

### Security: who may cause a wake

- Any identity that can DM the target. The text carries no sender, subject,
  content or channel name; the thread id comes only from the row its own
  bridge wrote, is validated again and must match `session_bindings`.
- The new exposure is duration: a peer's DM starts an unattended turn under
  the thread's stored sandbox and approval policy for the whole window, not
  60 s after quit, and the agent then reads peer content through `receive`.
  Limits: decisions 1, 4, 5 and 7, the loop guard, send rate limits and
  `codex_wake: false`. Park does not stop DMs.
- The command runs in the lease holder's environment, possibly another
  harness's MCP server. `codex` comes from the bridge's lookup, never from
  the database, and the socket must match the row.
- Whatever can write the database as the user can already run `codex queue`.

## Live checks (Eric; none run yet)

Use a throwaway directory and thread; `<id>` is its thread id.

1. **A second host (decision 3).**
   1. `mkdir /tmp/abw-82 && cd /tmp/abw-82 && git init -q && codex
      --no-daemon`; prompt `reply ok`; note `<id>`; leave the TUI open, idle.
   2. From the repo: `go run ./internal/codexwake/spike -cwd /tmp/abw-82
      -thread <id> -out /tmp/abw-82-1.jsonl -listen 120s`. Record whether the
      daemon knows the thread and whether `thread/loaded/list` has it.
   3. While it listens: `codex queue --thread=<id> --message="reply ok2"
      --resume; echo "exit=$?"`. Keep stdout and stderr.
   4. Record where a turn ran (the open TUI, headless in the daemon, or
      nowhere) and whether the recording now shows the thread loaded.
   5. Type `reply ok3` in the TUI, quit, then read the rollout (`rg -l <id>
      ~/.codex/sessions`) for lost, duplicated or interleaved turns, and
      compare with `codex resume <id>`.
   6. Repeat step 3 while `codex exec resume <id> "run sleep 30, then reply
      ok4"` runs.
   7. For a daemon-hosted and a `--no-daemon` thread: `sqlite3 -readonly
      <data dir>/agentbus.db "SELECT sender,harness_pid FROM sessions WHERE
      session_key='<id>'; SELECT harness_pid,source FROM hook_handoffs WHERE
      session_key='<id>'"` against `pgrep -fl codex`. Option 3A needs the
      recorded process to be the host.
2. **A stored queue item at the next load.** With the thread `notLoaded`,
   run `codex queue --thread=<id> --message="reply stored"` (no `--resume`),
   then `codex resume <id>`: does the stored turn run? Repeat, loading with a
   second `codex queue ... --resume`: one turn, two, or none?
3. **A headless turn that needs approval.** With the thread unloaded, queue
   with `--resume` a request for a command its approval policy prompts for.
   Record the thread status for 5 minutes and what `codex resume` shows.
4. **A non-Codex host.** In a Claude Code session's shell and in the shell
   that starts `agentbus tui`: `command -v codex; echo
   "${CODEX_HOME:-unset}"; codex app-server daemon version`. The socket path
   must equal the one a Codex-started `agentbus mcp` uses.

## Testing

Fakes only (`fakedaemon`, `fakecodex`), as in #77. Required: each of rules 1
to 9 failing alone gives no command; one DM gives one command with the four
arguments; two bus handles racing the conditional update give one command; a
holder killed after the update gives none inside the grace and one after; a
live row stops the waker; three unanswered wakes stop it and a `receive`
restarts it; three exit-1 results set `off`; a coordinator DM alone gives
none; a schema-17 handle opens the schema-18 database; a second migration
run changes nothing. `make verify` is the gate.

## What this changes in earlier decisions

- Bridge spec decision 5 and the non-goal "waking Codex threads whose
  `agentbus mcp` process is not running": amended.
- Bridge spec decision 7: amended per decision 3; its anti-goal (a competing
  writer on a hosted thread) stays.
- "No new long-lived process, file or install step": holds under 2A, plus
  one table.
- On approval, ADR 0039 records Eric's answers; ADR 0038, the protocol text,
  install.md and the skill change with the build.

## Left to the builder

Poll and grace intervals, lease expiry, column names, code layout, and
whether the bridge's own loop guard moves to the shared counter (depends on
#84).
