# ADR 0037: coordinated upgrade

Status: Accepted for the decisions below marked "Human decisions" (approved by Eric 2026-12-09). The rulings were made while building the feature and are recorded as built; the two open questions are unresolved. Amends ADR 0035 (decision 7 is removed; decision 5 and rulings 1 and 4 are superseded for the upgrade to this release). Issue #66.

## Context

Agentbus has no daemon: every agent's MCP server, every `agentbus wait` and every hook is its own process, and each runs the installed binary. Upgrading meant replacing the binary and hoping. ADR 0035's `min_compatible_schema` makes every running process return `restart_required` at once when a migration raises it, and on Windows `scoop update` and `winget upgrade` cannot replace the files of a running program. Nothing gave an agent a chance to finish a step, write a handoff or save a memory first, and nothing told the user which agents were still running.

The design is in [2026-12-09-coordinated-upgrade-design.md](../superpowers/specs/2026-12-09-coordinated-upgrade-design.md). The plan is [2026-12-09-coordinated-upgrade.md](../superpowers/plans/2026-12-09-coordinated-upgrade.md).

## Decision

### Human decisions (Eric, 2026-12-09)

1. **Release scope.** No release ships schema 17 alone. The next release ships schema 17 together with this mechanism, and it may be a breaking change.
2. **Meaning of breaking.** Running 1.23.x MCP servers are not expected to keep working after the upgrade. The upgrade must preserve all existing database data, so that once every MCP server is restarted on the new binary, all previous data is intact and agents adopt the schema 17+ behaviors (session-key identity, workspace binding).
3. **Agentbus is the communication mechanism.** No new side channel: the drain notice, readiness replies and restart instruction are agentbus messages.
4. **Flow.** Notify every agent that agentbus is shutting down for an upgrade; each gets to a pause point as soon as possible and tells agentbus it is ready; once every agent is ready, agentbus sends each one a final DM telling it to restart (or otherwise unload and reload the agentbus MCP server).
5. **The TUI restarts automatically** on macOS and Linux.
6. **Windows TUI:** a dialog over the TUI: "Agentbus upgrade in progress, TUI must be upgraded now. Press any key to exit, and then upgrade agentbus before restarting." When the install mechanism is known, the dialog also gives the exact command, e.g. "Run `scoop update agentbus` to upgrade and then run `agentbus tui` to resume".
7. **The user installs the new binary** (approved with the flow below): agentbus never runs a package manager.
8. **Install timing is per OS.** macOS and Linux: the coordinator asks the user to install as soon as the drain starts, so the final DM's restart loads the new binary. Windows: the final DM tells the agent to stop and tell the user to install, then reconnect; the coordinator prints the install command once every old process has exited. An old build started too early simply runs, not upgraded.
9. **Deadline auto-forces.** The drain deadline is stored in the database and configurable (default 30 minutes); when it passes, the drain moves to `final` on its own. Stragglers get the final DM and their servers exit.

Beyond these nine, Eric also decided (2026-12-09, recorded in the design) that readiness does not wait on subagent rows in code: the drain DM tells the agent to bring each subagent to a pause point and stop its agentbus use before replying.

### Proposed implementation rulings

The rulings are as built. Each was checked against the code when this ADR was written.

1. **Storage.** Two tables in schema 17, created by the same transaction that adds the session-key tables. `upgrade_drain` is one row (`id` is always 1) with `drain_id`, `phase` (`none`, `draining` or `final`; the column has a CHECK and Go rejects any other value it reads), `started_at`, `deadline_at`, `final_at`, `ended_at` and `started_build`. `upgrade_participants` has `sender` (primary key), `drain_dm_seq`, `final_dm_seq`, `ready_at`, `ready_seq` and `ready_text`. `meta.value` is an integer column, so the state cannot live there.
2. **Coordinator identity.** `agentbus-upgrade`. `register` refuses it as a name and as the top segment of a parent. Its inbox `dm/agentbus-upgrade` is created when a drain starts. The bus writes its messages itself, with no session row, sender `agentbus-upgrade` and context `upgrade`, skipping the inspection hook and rate limits. The drain notice goes to `general` and the cancellation notice to `general` and to every participant, and a closing line (`Agentbus upgrade finished`) goes to `general` when a drain completes; all carry the tags `maintenance` and `upgrade`. The final DM adds `needs-human`.
3. **Old versus new.** The design ends the drain "once no participant session row remains"; read literally, a participant that reconnects at once would hold it open, so rows are split by time. `final_at` is set when the drain enters `final` and cleared by cancel and by the next start. A process is drained when `final_at > 0` and it opened the bus at or before `final_at`. A session row is old when it was registered at or before `final_at`. `final` returns to `none` when no participant name has a live old row.
4. **Readiness.** Any send by a participant to `dm/agentbus-upgrade` while the phase is `draining` counts as ready, with or without `reply_to` (models omit it). The first one wins; later ones, and any after `final`, change nothing. The first line of the text (200 characters at most, control characters dropped) is shown to the user.
5. **Who advances.** Every reader: `DrainStatus` advances first when a transition is due. Callers are the MCP server's drain watcher (every 2 seconds), the TUI's status tick (every 5 seconds), `agentbus upgrade`, `register`, the hooks and `wait`. Nothing depends on the coordinator command staying open or on the maintenance lease. The deadline therefore forces `final` even when only MCP servers are running.
6. **Final DM recipients.** Every participant, whether or not its session row is live at the flip: one that left during the drain reads the restart order when it returns, and the DM tells an agent whose tools already work to ignore it. Without it a returning agent would obey the drain DM ("keep your wait running, a final message will tell you") and never be released. The drain DM goes to the live, top-level, non-TUI sessions when the drain starts; cancel sends its DM to every participant too, and completion posts one closing line on `general`.
7. **Server exit.** A drained server answers every tool except `receive` with `restart_required`, and exits a few seconds (3 seconds, plus up to 2 seconds for the watcher's poll) after the final DM of every participant row it owns has been handed out by `receive` (the subscription's cursor or pending batch end is at or past `final_dm_seq`), and in any case about a minute (60 seconds plus the poll) after `final_at`. A `receive` blocked in `wait_seconds` is canceled when the server decides to exit, so it does not extend either bound. A server that owns no participant row (a Codex subagent's, for example) uses the 60 seconds only.
8. **Wait exit code.** 5, with one line on stderr. It also covers `restart_required`: a build too old for the database. A wait checks for messages first, so the final DM still wakes its agent; a guarded wait reads the drain phase before it looks for messages, so a flip between the two steps cannot hide the final DM. A wait of an identity that has registered again from a new process is not stopped, and once the drain is complete a wait of a process that opened after `final_at` is never stopped, whether or not its session row is live.
9. **TUI key.** `U`, in normal mode (in compose it types). It starts a drain or attaches to the one running; `F` then `y` forces, `C` then `y` cancels.
10. **A different build.** The TUI records, at start, the path it was invoked by (unresolved, so Homebrew's `bin` symlink is followed anew on each poll) and that file's identity. A different build is a file at that path that `os.SameFile` says is another file, or whose size or modification time changed, that is identical on two polls 1 second apart, and that runs `version` with exit 0. `r` restarts at once, for a TUI started after the install.
11. **`--force` with no drain** is an error (exit 2); `--cancel` with no drain prints so and exits 0. Ctrl-C or SIGTERM in an attached `agentbus upgrade` detaches, leaves the drain running and exits 130, so `agentbus upgrade && <install command>` does not go on.
12. **Install detection** knows Homebrew, Scoop, winget, `install.sh` (`~/.local/bin` or `AGENTBUS_INSTALL_DIR`) and `install.ps1` (`%LocalAppData%\Programs\agentbus` or `AGENTBUS_INSTALL_DIR`), the Windows twin of `install.sh`. Anything else gets a pointer to the install guide.
13. **Session-key reuse (issue #68).** Not part of this ADR's mechanism: see ADR 0035 ruling 6.
14. **Stop hook.** "Never block or loop" is read as: the hook's ordinary one-time report of unread messages still runs for a participant that has not replied (that is how a busy agent learns of the drain at the end of its turn); it prints nothing for a participant that has replied, for anyone while the phase is `final`, and for a session row older than `final_at`.
15. **Two readings of the design, stated.** A subagent of a participant may register in `final` as well as in `draining` (old servers refuse every tool by then, so this only admits subagents of a participant that has already restarted). On Windows the install command waits for every live session row to be gone, restarted ones and the TUI's included, not only the participants' old rows: any of them holds the old executable open. `agentbus upgrade --status` is narrower: it reports waiting only while an old participant row or a live `wait` pidfile exists.

Also as built, from review:

- A session that registers with the TUI context is never refused during a drain.
- `register` and the `SessionStart` hook admit only participants while a drain runs: a same-key reuse, a `/clear` from a participant's process, a `--resume` whose key is bound to a participant name, or a subagent of a participant. Anything else gets `upgrade_in_progress` (retryable), and the hook prints a line telling the agent not to register.
- Builder decision 13 (issue #68) is ruling 6 of ADR 0035. Decision 16 (issue #69) is split: the Antigravity `Stop` reason and the unknown `-format` line are in the ADR 0036 amendment; the rest is here. A wait whose session row belongs to a different harness process prints one stderr line and keeps exit 3; ancestry matching is not added, because nested harnesses would be mistaken for one. A handoff directory that no longer exists is skipped and `register` falls back to the next directory source.

### Open questions

These are not decided. No code in this release depends on them.

1. **Early install plus a floor-raising migration (macOS and Linux; issue #71).** Decision 8 has the user install during `draining`. From then on every short-lived process of the new build (a hook, `agentbus wait`, any CLI command) opens the database and migrates it. If that migration raises `min_compatible_schema`, running servers return `restart_required` before their agents reach a pause point, which defeats the drain. It cannot happen in this release, because no migration past 17 exists. Before the first floor-raising migration ships, decide between:
   - A. `Open` refuses to run such a migration while the phase is `draining`, and hooks fail open;
   - B. macOS and Linux also install only after `final`;
   - C. accept it.
2. **`/clear` in `agy` versus a second tab in a shared host process (issue #72).** Nothing agentbus sees today tells `/clear` in the `agy` CLI from a second tab in a Desktop or IDE host whose process has the same name (the verification spike never ran Desktop or the IDE). This release adds the one guard provable from bus data: a process that already holds two or more keyed conversations never clears on a new key. The first-to-second-tab case is left as it was. Options:
   - A. Leave it until a Desktop and IDE probe reports the host's process name and `clientInfo`, then write a rule from them;
   - B. Stop treating a new key as `/clear` for a process named `agy`: a `/clear` in the CLI then registers a second name and leaves the first row to lapse.

## Consequences

- 1.23.x has no `restart_required` check and no drain code. A running 1.23.x process is not stopped by the new binary, and a 1.23.x binary started after the upgrade refuses to open the schema 17 database ("database schema version 17 is newer than this binary supports"). The upgrade from 1.23.x is therefore not coordinated: stop every agent session and the TUI, install, start them again. No data is lost. Later upgrades use `agentbus upgrade`.
- The drain cannot wedge: every reader advances it, the deadline (`upgrade_drain_minutes`, default 30, 1 to 1440) forces `final` on its own, a crashed `agentbus upgrade` leaves state that the next run attaches to, `--cancel` ends it in any phase, and a drained server exits about a minute after `final_at` at the latest, even inside a waiting `receive`.
- A second `agentbus upgrade` attaches to the running drain; two at once share one state (the start is a single conditional write). A participant that replies twice, or after `final`, changes nothing. A migration interrupted mid-way rolls back.
- A participant that restarted before it read its final DM is told, in that DM, to ignore it when its agentbus tools already work.
- A wait, `watch` or hook of the drained build exits 5 (waits) or stays quiet (hooks); none loops. Exit 5 also means a build too old for the database, so a script that waits on agentbus must treat it as "register again, then wait", not as an error to retry.
- ADR 0035's pre-upgrade compatibility is removed: `SessionStart` always hands off by session key, and `min_compatible_schema` is 17, so schema 16 processes are expected to restart. Keyless registration stays for harnesses with no session hook (Grok Build).
- Agentbus never runs `brew`, `scoop`, `winget` or the install script. The user installs; the coordinator prints the command.
