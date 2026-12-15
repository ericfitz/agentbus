# Outliving Codex waker: design

Issue: #82. Status: decided 2026-12-14; implementation approved by Eric 2026-12-15 (he runs no
live check himself: the agent drives live check 1 through tmux). **Human decision (Eric, 2026-12-14):** #82 gets a
spec now; implementation waits for his approval. Eric answered the seven decisions on 2026-12-14:
1A, 2A, 3A, 4A, 5C, 6A, 7A (see "Decisions for Eric"). Follows #77: ADR 0038, `2026-12-12-codex-wake-bridge-design.md` ("the bridge spec")
and `2026-12-12-codex-wake-spike-findings.md` ("findings").

## Intent

The #77 bridge lives in each Codex thread's `agentbus mcp` process, which exits when the app-server
daemon unloads the thread, about 60 s after the last client leaves (findings, Live check step 4).
The identity then has no live session row and its messages wait for the next session (bridge spec
decision 5). This design lets another agentbus process run `codex queue --resume` for it. Each such
wake is headless, reloads the thread (about 11 s, Finding 12) and runs a turn under the thread's
stored sandbox and approval policy with no human present, so most decisions below are about limits.

## Facts this design rests on

- `EndSessions` deletes the session row when the MCP server stops, and `session_bindings` has no
  harness column: nothing durable marks an offline identity as a Codex thread.
- A schema-17 build opens a database with a higher `user_version` while `min_compatible_schema`
  stays 17, and runs no DDL against it (`internal/bus/bus.go`, `newer`): an additive schema 18 needs
  no drain.
- **Decision 7's open check, from help text (CLI 0.177.4, 2026-12-14):** `codex resume` takes
  `--no-daemon`, "Run without the shared background server, even if it is already running", and
  `codex exec resume` exists. Codex can host a thread outside the daemon, so `notLoaded` does not
  prove a thread is unhosted. What the daemon does when it then resumes one was not observed (live
  check 1).
- For a daemon-hosted thread the session row's `harness_pid` is the daemon's (one live row read
  2026-12-14); `codex app-server daemon version` reports no pid. What a `--no-daemon` host records
  was not observed.

## Build or adopt

A launchd user agent or systemd user unit would keep a process alive across logins, but nothing
needs that: `main.go` has no send command, so a message to wake for appears only while an `agentbus
mcp` or TUI is running. A service would add what ADR 0037 says agentbus lacks ("Agentbus has no
daemon"), with a plist and a unit to install, remove and restart on every upgrade. Codex itself:
`codex queue --resume` already reloads and runs a thread; `codex features list` 0.177.4 shows
`wake_on_agent_messages` and `agent_message_board` as "under development, false" (not run, so
unknown; watch them as a replacement). **Recommendation: build no service.** Adopt `codex queue
--resume` and the ranked lease that MCP servers and the TUI already compete for (ADR 0034).

## Decisions for Eric

**Human decisions (Eric, 2026-12-14):** 1A, 2A, 3A (run live check 1 first, then the host check),
4A, 5C (no standby window; the #84 cap is the only bound), 6A, 7A. "Recommend" is the architect's
view; Eric took every recommendation except decision 5.

1. **Is a closed Codex thread woken at all, and by default?**
   - A. Off by default; machine key `codex_wake_unloaded` (default false).
   - B. On whenever `codex_wake` is true.
   - C. Per identity: `agentbus standby -as <name>`, a marker like park.
   - No other harness wakes a closed session; B makes every quit Codex thread reachable by any peer;
     C adds a command and a file. **Recommend A.**
2. **Where the waker runs (process lifecycle).**
   - A. A goroutine in whichever live `agentbus mcp` or TUI holds a new `codex-wake` lease. Nothing
     to install, spawn or clean up, and the drain already counts its host. Gap: with no agentbus
     process alive (the sender quit right after sending) nothing is woken until one starts.
   - B. A detached `agentbus codex-waker`, spawned on demand, one instance by lock file. Closes the
     gap; needs a pidfile, orphan cleanup, its own drain exit and `upgrade --status` visibility.
   - C. An installed launchd or systemd user service. Survives logout; reverses #77 decision 2 and
     "no new long-lived process, file or install step", changes `install`/`uninstall` (ADR 0029),
     wakes backlog at login.
   - **Recommend A.**
3. **Revisit #77 decision 7 (never fire at a thread the daemon does not list as loaded), now that
   another host is known to be possible.**
   - A. Fire at an unloaded thread only when agentbus sees no other host: no live session row for
     the name or key, and no unexpired `hook_handoffs` row for the key from a live process other
     than the daemon. Residual: a host that ran no SessionStart hook is invisible.
   - B. Build nothing until live check 1 shows Codex refuses or tolerates a second host.
   - C. Fire on `notLoaded` alone and document the risk.
   - **Recommend:** run live check 1 first, then A.
4. **Which messages wake a closed thread.**
   - A. DMs only.
   - B. The loaded bridge's rule: channels, tags and DMs (parked: DMs).
   - B lets channel chatter start unattended turns. **Recommend A.**
5. **Standby window after a human last used the thread.**
   - A. Fixed, default 24 h, key `codex_wake_unloaded_hours`.
   - B. Until the session binding is pruned (`cursor_idle_hours`, default 72).
   - C. None; only the #84 cap.
   - The cap bounds how many wakes follow a human turn; the window bounds when. Without it, the
     first agentbus process after a reboot wakes threads for days-old messages. **Recommend A.**
6. **Where the target record lives.**
   - A. A new table, schema 18, additive; `min_compatible_schema` stays 17.
   - B. Files under the data directory, like park; no schema change.
   - C. New columns on `session_bindings`.
   - Firing needs a compare-and-set shared across processes: one UPDATE in A; in B a lock file
     (`lockFile`, `internal/cli/waitlock.go`) plus stale-file cleanup. **Recommend A.**
7. **Order with #84 (headless wake cap), and where its count lives.** Its draft picks approach 2A, a
   count per `agentbus mcp` process; every wake here starts a new process, so under 2A the cap never
   binds for this waker.
   - A. #84 lands first; then its count moves into the table of 6A, where both wakers update it.
   - B. #84 takes its approach 2B (a count file) now; this waker adds to it.
   - C. #82 ships with its own fixed cap, separate from #84's.
   - **Recommend A.**

## Proposed design (the decisions above; 5C amends rule 6)

### Target record

Table `codex_wake_targets`, one row per identity: `sender`, `thread_id`, `socket_path`, the daemon's
`harness_pid` and `harness_start`, `human_seen_at`, `headless_wakes`, `last_wake_at`,
`wakes_unanswered`, `off`.

- Written only by the #77 bridge, in the process that owns the identity, once the daemon lists its
  thread as loaded. No peer supplies a thread id.
- `human_seen_at` is the last human prompt: set when the row is created, and to the mtime of #84's
  human-turn marker whenever the bridge or the lease holder takes that marker, which also zeroes
  `headless_wakes`. The holder takes it before rules 6 and 7, so a prompt followed by a quit still
  counts. This asks two changes of #84: `NoteHumanTurn` refreshes an existing marker's mtime, and `TakeHumanTurn` exposes the marker's mtime to its caller. No wake
  moves `human_seen_at`; a successful `receive` zeroes `wakes_unanswered` only.
- Deleted on rename, on a register under another key or by a non-Codex client, by `agentbus reset`,
  and by the maintenance tick once the binding is gone.

### Who is woken (the new rule)

Today: "An identity with no live session row isn't woken." New: the lease holder wakes an identity
when all of these hold.

1. `codex_wake` and `codex_wake_unloaded` are true in the holder's config.
2. A target row exists with `off` 0; `thread_id` passes `ValidThreadID`; `session_bindings` still
   maps it to that sender; `socket_path` equals the socket the holder resolved itself.
3. No live session row holds the name or the key (if one does, the in-process bridge has the job).
4. The daemon reports the thread loaded and `idle` (reloaded or reopened, agent not yet registered:
   the daemon is the host), or not loaded with decision 3's host check passing. Never `active`,
   `systemError` or an unknown status. **Human decision (Eric, 2026-12-15): the loaded-and-idle
   case stays in.**
5. An unreceived DM for it exists (decision 4) that is not its own and not from the coordinator
   `agentbus-upgrade`: ADR 0037 ruling 6 leaves a final DM for participants that left, and it must
   not reload a thread.
6. *(Dropped by decision 5C: no standby window. `human_seen_at` stays in the row for diagnostics.)*
7. `headless_wakes` is under the #84 cap, `wakes_unanswered` is under 3, and `last_wake_at` is older
   than the grace.
8. The drain phase is `none`.

Host check (3A): "the daemon" is the process on the target row, so the handoff row a wake leaves
when its agent never registers should not block; that such a row records the daemon's pid was not
observed (live check 1, step 7). After a daemon restart that pid is stale and the leftover blocks
the unloaded wake until it expires (24 h, ADR 0035 decision 8) or a bridge re-arms the row: it fails
closed. The builder may instead take the daemon's pid from the control socket's peer credentials.

### The waker

- Competing for the `codex-wake` lease: `agentbus mcp` and TUI processes that pass the bridge's
  probes (a `codex` with `queue`, a daemon socket), ranked and released as in ADR 0034. Never on
  Windows (no daemon socket support); macOS is the live-check target; Linux runs the same code and,
  like #77, has no live check.
- The holder checks targets every few seconds with the read-only `Bus.Wait` (it needs `as`
  subscribed, not registered by the caller) and opens one read-only daemon connection only while a
  target has a qualifying message.
- Firing is one conditional update: set `last_wake_at` and add 1 to `wakes_unanswered` and
  `headless_wakes` where `last_wake_at` still has the value read. Only the process whose update
  changed the row runs the command.
- Command, refusals, timeout and exit-code table are the bridge's: `codex queue --thread=<id>
  --message=<text> --resume`. The text is the wake head without the status nudge, which an offline
  agent would always get (**human decision, Eric, 2026-12-15**); `agentbus unpark` and #84's `humanPrompt` both read it as a
  wake.
- The reload runs SessionStart, the agent registers with its key and a new in-process bridge starts;
  the live row fails rule 3 and the waker steps back. Three exit-1 results in a row (a deleted
  thread, say) set `off`; the thread's next bridge clears it.

### #84 cap

The #84 draft (`2026-12-14-codex-headless-wake-cap-design.md`, commit af9c944) records Eric's
decision of 2026-12-14: after 3 wake turns since the last turn that did not come from `codex queue`,
stop until one happens; a marker file written by the UserPromptSubmit hook is the signal. This
design uses both, with the mtime change above and the count per identity and durable (decision 7).
A quit thread then gets at most 3 wakes, from either waker, until a human types again.

### Upgrade drain

- No fire while `upgrade_drain.phase` is `draining` or `final`. `DrainSilencesStop` does not cover
  this: in `draining` it is true only for a participant that replied ready, and `register` admits
  only participants (ADR 0037), so a wake would start an agent the drain is stopping.
- The waker is a goroutine of a process the drain already ends (ADR 0037 ruling 7). It owns no
  session row, participant row or pidfile, so it cannot hold a drain open and `upgrade --status` is
  unchanged. A `codex queue` child is killed with its host, as today. Afterwards the new build takes
  the lease (version ranks first); an old `agentbus mcp` never competes.

### Second run, overlap, leftovers

- **Second run, or a new holder.** State is in the row: `last_wake_at` inside the grace (builder's
  call, about 60 s) means a wake is in flight. A holder that died between the update and the command
  skips that wake; the next one fires after the grace.
- **Two wakers.** The lease, then the conditional update. Rule 3 separates the waker from the
  in-process bridge.
- **A human reopens the thread as the waker fires.** The message runs as its own turn (Findings 10
  and 11): one extra turn, as #77 accepts.
- **Leftovers.** A timed-out command or failed resume may leave an item in Codex's queue store,
  which the waker never reads or cleans. Each such fire counts, so at most three pile up (live check
  2). A crash or reboot leaves a valid row and an expired lease; old rows end when the binding is
  pruned (`cursor_idle_hours`, default 72 h), since the maintenance tick deletes them then.

### Security: who may cause a wake

- Any identity that can DM the target. The text carries no sender, subject, content or channel name,
  and no peer supplies the thread id.
- The new exposure is duration: a peer's DM starts an unattended turn under the thread's stored
  sandbox and approval policy until the binding is pruned (decision 5C: no window), not 60 s after quit, and the agent then reads
  peer content through `receive`. Limits: decisions 1, 4 and 7, the loop guard, send rate limits
  and `codex_wake: false`. Park does not stop DMs.
- The command runs in the lease holder's environment, possibly another harness's MCP server; `codex`
  comes from the bridge's lookup, never from the database. Whatever can write the database can
  already run `codex queue`.

## Live-check results and the auto_review ruling (2026-12-15)

Checks 1 to 4 ran on 2026-12-15 (findings note, "#82 live checks"). The daemon refuses a second
host and the item runs at the real host; `codex queue` exits 0 even when nothing ran; an
interrupted turn pauses the queue; Codex's guardian (`approvals_reviewer = 'auto_review'`)
approved an out-of-workspace command in a headless wake. **Human decision (Eric, 2026-12-15):**
build as specced; document the `auto_review` exposure in install.md, the ADR and the
`codex_wake_unloaded` key's description; no code change for it.

## Live checks (run 2026-12-15; results in the findings note)

Use a throwaway directory and thread; `<id>` is its thread id.

1. **A second host (decision 3).**
   1. `mkdir /tmp/abw-82 && cd /tmp/abw-82 && git init -q && codex --no-daemon`; prompt `reply ok`;
      note `<id>`; leave the TUI open, idle.
   2. From the repo: `go run ./internal/codexwake/spike -cwd /tmp/abw-82 -thread <id> -out
      /tmp/abw-82-1.jsonl -listen 120s`. If it exits at once (the daemon cannot read the thread),
      keep its error and go on.
   3. Within the 120 s: `codex queue --thread=<id> --message="reply ok2" --resume; echo "exit=$?"`.
      Keep stdout and stderr.
   4. Record where a turn ran (the open TUI, headless in the daemon, or nowhere); rerun step 2 to
      see whether the daemon now lists the thread.
   5. Type `reply ok3` in the TUI, quit, then read the rollout (`rg -l <id> ~/.codex/sessions`) for
      lost, duplicated or interleaved turns.
   6. Repeat step 3 while `codex exec resume <id> "run sleep 30, then reply ok4"` runs.
   7. For the `--no-daemon` TUI and for a daemon-hosted thread, before and after the agent
      registers: `sqlite3 -readonly ~/.local/share/agentbus/agentbus.db "SELECT harness_pid FROM
      sessions WHERE session_key='<id>'; SELECT harness_pid,source FROM hook_handoffs WHERE
      session_key='<id>'"` against `pgrep -fl codex`. Option 3A needs the TUI's pid for the first
      and the daemon's for the second.
2. **A stored queue item at the next load.** With the thread `notLoaded`, run `codex queue
   --thread=<id> --message="reply stored"` (no `--resume`), then `codex resume <id>`: does the
   stored turn run? Repeat, loading with a second `codex queue ... --resume`: one turn, two, or
   none?
3. **A headless turn that needs approval.** With the thread unloaded, queue with `--resume` a
   request its approval policy prompts for. Record the status for 5 minutes and what `codex resume`
   shows.
4. **A non-Codex host.** In a Claude Code session's shell and the shell that starts `agentbus tui`:
   `command -v codex; echo "${CODEX_HOME:-unset}"; codex app-server daemon version`. The socket path
   must equal the one a Codex-started `agentbus mcp` uses.

## Testing, and what changes

Fakes only (`fakedaemon`, `fakecodex`), as in #77. Required: each of rules 1 to 8 failing alone
gives no command; one DM gives one command with the four arguments; two bus handles racing the
conditional update give one command; a holder killed after the update gives none inside the grace
and one after; three unanswered wakes stop the waker and a `receive` restarts it; the #84 cap holds
across a simulated reload; a prompt, a quit and then a DM give one command; three exit-1 results set
`off`; a schema-17 handle opens the schema-18 database; a second migration run changes nothing.
`make verify` is the gate.

Amended: bridge spec decision 5 and its non-goal "waking Codex threads whose `agentbus mcp` process
is not running"; decision 7, per decision 3 (its anti-goal, a competing writer on a hosted thread,
stays). On approval a new ADR records Eric's answers; ADR 0038, the protocol text, install.md and
the skill change with the build. Left to the builder: poll and grace intervals, lease expiry, column
names and code layout.
