# ADR 0039: outliving Codex waker

Status: Accepted (design decided by Eric 2026-12-14; implementation approved and three rulings added 2026-12-15). Issue #82. Amends [ADR 0038](0038-codex-wake-bridge.md) (human decisions 5 and 7, and where the #84 headless count lives). Built (#82); the values under "Builder's calls" are the as-built ones.

## Context

The #77 bridge runs in each Codex thread's own `agentbus mcp` process. That process exits when the app-server daemon unloads the thread, about 60 s after its last client leaves, and from then on nothing runs `codex queue --resume` for the identity: its messages wait for the next session (ADR 0038, human decision 5). `EndSessions` deletes the session row and `session_bindings` has no harness column, so nothing durable marks an offline identity as a Codex thread.

The design is in [2026-12-14-codex-outliving-waker-design.md](../superpowers/specs/2026-12-14-codex-outliving-waker-design.md), the plan is [2026-12-15-codex-outliving-waker.md](../superpowers/plans/2026-12-15-codex-outliving-waker.md), and the live checks are in [2026-12-12-codex-wake-spike-findings.md](../superpowers/specs/2026-12-12-codex-wake-spike-findings.md), "#82 live checks (2026-12-15)".

Build or adopt: a launchd or systemd user service would add the daemon that ADR 0037 says agentbus does not have, with install, removal and restart on every upgrade, and nothing needs it, because a message to wake for appears only while some agentbus process is running. Codex's own `wake_on_agent_messages` feature is listed as under development and off in 0.177.4. The design adopts `codex queue --resume` and the ranked lease of ADR 0034 and builds no service.

## Decision

A live `agentbus mcp` or agentbus TUI process that holds a new `codex-wake` lease runs `codex queue --thread=<id> --message=<text> --resume` for a Codex identity that has no live session, when a durable target record and the eight rules of the spec ("Who is woken") allow it. Each such wake is headless: it reloads the thread and runs a turn under the thread's stored sandbox and approval policy with no person present.

### Human decisions (Eric)

Decisions 1 to 7 were answered on 2026-12-14 (the spec's "Decisions for Eric"); Eric took every recommendation except decision 5.

1. **1A: off by default.** A closed Codex thread is woken only when the machine key `codex_wake_unloaded` is true (default false), and `codex_wake` is true.
2. **2A: no new process.** The waker is a goroutine in whichever live `agentbus mcp` or agentbus TUI process holds the `codex-wake` lease. Nothing is installed, spawned or cleaned up. Accepted gap: with no agentbus process alive, nothing is woken until one starts.
3. **3A: fire at an unloaded thread only when agentbus sees no other host,** after running live check 1 first. No other host means no live session row for the name or the key, and no unexpired `hook_handoffs` row for the key from a live process other than the daemon. Accepted residual: a host that ran no SessionStart hook is invisible. This amends ADR 0038 human decision 7; its anti-goal, a competing writer on a hosted thread, stays.
4. **4A: direct messages only.** Channel and tag messages never wake a closed thread.
5. **5C: no standby window.** Nothing limits how long after the last human prompt a thread may be woken; the #84 cap is the only bound, and the record ends when the session binding is pruned (`cursor_idle_hours`). The architect recommended a 24 h window (5A); Eric chose 5C. `human_seen_at` stays in the record for diagnostics.
6. **6A: the target record is a new table, schema 18, additive.** `min_compatible_schema` stays 17, so the release needs no drain for it.
   - **Amended 2026-12-17 (human decision, Eric, ADR 0037 decision 22, #78):** the floor is 18 from 1.27.0, so this release does go through the drain. Accepted costs: 1.26.0 processes are cut off with `restart_required` (`agentbus wait` exits 5) once 1.27.0 opens the database, and there is no downgrade to 1.26.0 without a database backup.
7. **7A: #84 first, then its count moves into the table.** The headless count is per identity and durable, and both wakers update it: a quit thread gets at most 3 wakes, from either waker, until a person types again. This supersedes the "count per `agentbus mcp` process" ruling recorded in ADR 0038.
8. **The loaded-and-idle case stays in rule 4 (2026-12-15).** A thread the daemon reports loaded and `idle` whose agent holds no session row (reloaded or reopened, not yet registered) is woken; the daemon is its host.
9. **The wake text drops the status nudge (2026-12-15).** It is the wake head alone; an offline agent would otherwise always get the nudge.
10. **Build as specced despite the `auto_review` result (2026-12-15).** Live check 3 showed Codex's guardian reviewer (`approvals_reviewer = 'auto_review'`) approving an out-of-workspace command in a headless wake. No code change; the exposure is documented in `docs/install.md`, here, and in the description of `codex_wake_unloaded`.
11. **Eric runs no live check himself (2026-12-15).** The agent drove live checks 1 to 4 through tmux.

### Facts from the live checks (2026-12-15, Codex 0.177.4)

- The daemon refuses to become a second host (`already has an active writer`), and the queued item runs once at the real host. Decision 3A's host check holds but is not the only protection.
- `codex queue` exits 0 when the resume was refused and when the thread's queue is paused after an interrupted turn. Exit codes cannot show that a wake did not run; only the unanswered-wake guard bounds those cases (three wakes, then none until a `receive`).
- A queued turn can be lost when a `codex exec` host exits, and items stored behind an interrupted turn all run after the next typed prompt.
- A non-Codex shell resolves the same `codex` and the same daemon socket as a Codex-started `agentbus mcp`.

### Builder's calls (not human decisions; as built)

- Table `codex_wake_targets` (schema 18), one row per identity: `sender`, `thread_id`, `socket_path`, `harness_pid`, `harness_start`, `human_seen_at`, `headless_wakes`, `last_wake_at`, `wakes_unanswered`, `failed_wakes`, `off`. Only the #77 bridge creates a row, in the process that owns the identity, once the daemon lists the thread as loaded.
- The lease is a second row, `codex-wake`, in `leases`, ranked and released as ADR 0034 describes; expiry 150 s. Processes compete only after the bridge's probes pass (a `codex` with `queue`, a daemon socket), never on Windows.
- Poll 5 s; two status reads 2 s apart that must agree; 90 s between wakes of one thread (above the 60 s command timeout plus the reload).
- Firing is one conditional update on `last_wake_at`; only the process whose update changed the row runs the command. Every fire counts, whatever the command then does.
- Limits: 3 wakes without a `receive` (`wakes_unanswered`); 3 without a human prompt (`headless_wakes`, shared with the in-process bridge); 3 failed commands in a row (any non-zero exit other than 2, or a `codex` that could not start) set `off` until the thread's next bridge arms the row again; exit 2 turns that process's waker off and releases the lease (reason `codex queue rejected the arguments`). An unknown result (a timeout or kill) leaves the failure streak alone. Every fire counts when its conditional update commits.
- A process whose probes fail tries again every 60 s and does not compete for the lease meanwhile. The lease is renewed once less than half of its 150 s remains.
- The claim's `WHERE` re-checks `off`, both caps and "no live session", so it is atomic against the in-process bridge. `NoteCodexWakeResult` applies only while the row is still bound to the thread that was fired at, so a late result cannot land on a row re-armed under another thread.
- The in-process bridge writes only `headless_wakes` (and arms the row); its loop guard stays in memory. A bridge wake therefore sets no `last_wake_at` (no 90 s grace) and does not count toward `wakes_unanswered`.
- The bridge caps on the larger of its in-memory count and the durable count, and withholds the wake when the durable count cannot be read.
- `UnloadedWakePrompt` counts only direct messages from peers (not its own, not the `agentbus-upgrade` coordinator's) and peeks only `dm/<name>`. Residual: `receive_max_count` or more unreceived coordinator DMs ahead of a peer DM can still mask it.
- Loaded means listed and `idle`; not loaded means unlisted and `notLoaded`. Any other answer, an RPC error or an unknown status is no command.
- A handoff row with an unknown harness pid counts as another host.
- The row is deleted on a rename, a register under another key or by a non-Codex client, `agentbus reset`, and by the maintenance tick once the binding is gone. A schema-17 process does none of these; the binding check makes its leftovers inert.
- #84's marker: `NoteHumanTurn` refreshes the marker's mtime and the take exposes it; the bridge or the lease holder that takes it writes `human_seen_at` and zeroes `headless_wakes`.

## Consequences

- **Security.** Any identity that can DM a Codex agent can start an unattended turn in its closed thread, under the thread's stored sandbox and approval policy, for as long as the session binding lives (no window, decision 5C), not just for 60 s after quit. The agent then reads peer content through `receive`. With `approvals_reviewer = 'auto_review'` such a turn can run commands outside the sandbox with no person present. The limits are decisions 1, 4 and 7, the unanswered-wake guard, send rate limits and `codex_wake: false`. Park does not stop DMs. The wake text carries no sender, subject, content or channel name, and no peer supplies the thread id.
- The command runs in the lease holder's environment, which may be another harness's MCP server or the agentbus TUI; `codex` comes from the bridge's lookup, never from the database.
- With the key off, the waker does nothing, but three things still change. The headless count lives in the record, so it survives a restart of the thread's `agentbus mcp`: an identity whose prompt hook never fires gets 3 wakes for the life of its record, not 3 per process. The bridge withholds a wake while it cannot read that count. A parked agent's Stop-hook wake head peeks only its inbox, so a channel backlog no longer hides a DM.
- The bridge writes a record for every Codex identity whether or not the key is set, so turning the key on makes already-closed threads wakeable at once.
- A wake the daemon refuses, or one behind a paused queue, looks successful; it is bounded only by the two three-wake limits (`wakes_unanswered` and `headless_wakes`), and stored items may run later, after the next typed prompt.
- A lease holder whose environment resolves a different daemon socket wakes nothing, and no other process takes over while it lives.
- During an upgrade drain no wake fires, and the waker ends with its host process; it owns no session row, participant row or pidfile, so `agentbus upgrade --status` is unchanged. An old `agentbus mcp` never competes for the lease.
- Linux runs the same code and, like #77, has no live check. Windows has no waker.
