# Codex Wake Bridge (#77) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An idle Codex agent with unreceived agentbus messages gets one turn, started with `codex queue --resume`, whose prompt tells it to call `receive`.

**Architecture:** A new leaf package `internal/codexwake` holds three parts: a read-only JSON-RPC status client (WebSocket over the daemon's Unix control socket), a runner for the `codex queue` command, and a bridge state machine that runs the command when the thread is idle. `internal/mcpserver` starts one bridge per process after a successful top-level `register` from Codex and injects the bus-side functions (what to wait for, what text to send), which `internal/cli` exports from the Stop hook's code so the wake text has one source. `codexwake` imports neither `bus` nor `cli`.

**Tech Stack:** Go 1.27, pure Go (`CGO_ENABLED=0`), `github.com/coder/websocket` v1.8.16 (a dependency since Task 1), `github.com/modelcontextprotocol/go-sdk` v1.8.0, `modernc.org/sqlite`. Codex app-server protocol as recorded from daemon 0.177.4; `codex queue` as in CLI 0.177.3.

**Spec:** `docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md` (approved by Eric, commit bed8a7e; amended 2026-12-13 for the spike outcome). Findings: `docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md`. Read both before any task.

**Amendment (2026-12-12, Eric's answers after the first draft):**

- **Human decision:** spike both mechanisms and prefer `codex queue`. Codex 0.177.3 has `codex queue --thread <THREAD> --message <TEXT> [--resume]` ("Queue a message for an existing session"). Task 1 tests it beside `turn/start`. If it passes, execution stops after Task 1: the spec is amended to shell out to `codex queue` with the fixed prompt, and Tasks 2 to 8 are re-planned. If it doesn't, Tasks 2 to 8 run as written.
- **My call (not a human decision), confirmed acceptable by Eric:** a peer's automatic reply needs no mechanism of its own. The per-agent loop guard plus ordinary message semantics (own messages never wake; a handed-out batch doesn't count) give parity with the other harnesses.
- Eric accepted that the spike thread loads the global hooks and may register on the real bus as `agentbus-wake-spike`, and that a custom `CODEX_HOME` is a documented limit.

**Amendment (2026-12-13, after the spike):**

- Task 1 is done. Its outcome is QUEUE.
- **Human decision (Eric, 2026-12-13):** the bridge wakes a Codex agent with `codex queue --thread <id> --message <text> --resume`, always with `--resume` (spec, decision 4).
- Tasks 2 to 8 below replace the first draft's. They build the bridge around that command.
- The spec has two open questions for Eric, and this plan assumes Option A for both. Open question 1 (unloaded threads) changes no task under Option A. Open question 2 (keep the read-only status connection) decides whether Tasks 2 and 3 exist and what Tasks 6 and 7 look like. **Do not start Task 2, 3, 6 or 7 until Eric has answered Open question 2.** Tasks 4 and 5 depend on neither.

## Global Constraints

- Work lands directly on `main`, one commit per task, no push. Stage only the files the task names.
- Done gate for every task: `make verify`. Show its result before claiming done. Run the task's own tests first, and `go test -race ./internal/codexwake/... -count=1` for Tasks 2, 3, 4, 6 and 7 (`-race ./internal/mcpserver/ -run Wake` for Task 7).
- Pure Go, `CGO_ENABLED=0`. No new dependency. Everything must build for every release target (`make vet-cross`).
- On Windows the bridge compiles but is off. No build tags: Unix-socket and `os/exec` code compiles on Windows, the activation check refuses there, and tests that listen on a Unix socket or install the fake `codex` skip there.
- No new long-lived process, file or install step. No pidfile. The bridge never calls `GuardWaits` or `GuardUpgrade` on the shared bus. The only process it starts is `codex queue`, one at a time, never through a shell.
- The bridge never writes to the MCP stream, never blocks a tool call, and never acks or moves a cursor. `Bus.Wait` is its only read of messages. The child's stdin is closed and its stdout and stderr are captured, never inherited.
- Protocol methods the bridge may send on its socket connection: `initialize`, `initialized`, `thread/loaded/list`, `thread/read`. Never `turn/start`, `turn/steer`, `turn/interrupt`, `thread/start` or `thread/resume`, and never an answer to a server request.
- The wake command is exactly `codex queue --thread=<thread id> --message=<text> --resume`: four arguments, `--resume` always, no other flag. The thread id is the bridge's own session key and must be a canonical lower-case UUID. Never `codex exec resume` or `--last`.
- Wake text, fixed except for the name and counts: `Agentbus: N new message(s) for <as> on <channels>. Call receive (ack the previous batch) and handle what concerns you.` No subjects, senders or content.
- Config key `codex_wake`, default `true`. Codex client name `codex-mcp-client`.
- Builder's values (the spec leaves them open): settle delay 2 s, status poll 5 s, poll after a wake 1 s, grace after a wake 30 s, connection backoff 1 s doubling to 60 s, command backoff 5 s doubling to 10 min, command timeout 60 s, probe timeout 5 s, loop guard 3 wakes, request timeout 10 s, read limit 16 MiB.
- Tests never touch the real bus or the real daemon, and never run the real `codex`: `t.TempDir()` data directories, the fake daemon and the fake `codex` only. The one exception is Task 4 Step 1, which runs `codex queue --help` (it prints help and does nothing else) to record a fixture.
- Unrecognized input is refused by default, with a test: a thread status the bridge doesn't know, a method the fake daemon doesn't know, an argument shape the fake `codex` doesn't know, a session key that is not a UUID, a wake text of the wrong form, an exit code outside the table.
- Log lines: one per state change, never one per attempt. Bridge-off reasons at info level.
- American English. Search with `rg` and an explicit path. The repository is public: nothing committed may contain a home path, a user name, a real thread id or account details.

## Review Focus

1. **A wake turn lifts a park.** A turn another client starts runs the UserPromptSubmit hook, which is `agentbus unpark`: after a `turn/start` wake the spike identity's park file was gone (Finding 9). A parked agent woken by one DM would then be woken by every channel message. Expected: a park survives a wake turn. Not observed for a queued turn; the guard is harmless if the hook doesn't fire or carries no `prompt`. Test in Task 5, live check in Task 8.
2. **Activity inside the settle window.** The human starts a turn, or the agent calls `receive`, between the first message and the fire. Expected: no command. Tests in Task 6.
3. **What reaches `codex`'s command line.** The thread id comes from a session key that `bus.ValidSessionKey` lets begin with `-` and that `codex queue --thread` would also match against session names. Expected: only a canonical UUID is ever passed; the text is one argument that begins with `Agentbus: `; exactly four arguments; no shell. Tests in Task 4.
4. **The command or the daemon says no.** `codex queue` exits 1 every time, exits 2, hangs, or exits 0 while no turn runs; `initialize` fails after a Codex update; a dead socket file is left behind. Expected: quiet backoff, one log line per state, never two commands in flight, no retry after a timeout (the message may be stored), no effect on tool calls. Tests in Tasks 4 and 6.
5. **The wrong thread.** `/clear` or `/new` gives the conversation a new thread id; a keyless re-register clears the key; the daemon reports the thread `notLoaded`. Expected: the bridge follows the new thread or stops; it never fires at the old one and never at a thread that is not loaded. Tests in Tasks 6 and 7.
6. **Frames the bridge doesn't expect.** A notification larger than the library's 32768-byte default read limit, unknown methods, or a server-to-client request (approvals exist in `ServerRequest.json`). Expected: the connection stays up and no request is ever answered. Tests in Task 3.

## File Structure

| File | Responsibility |
|---|---|
| `internal/codexwake/spike/main.go`, `main_test.go` | Task 1 recorder for the real daemon; stays as the tool to re-record on a new Codex version |
| `internal/codexwake/testdata/spike-0.177.4.jsonl` | Recorded handshake and frames, redacted |
| `internal/codexwake/testdata/schema/0.177.4/*.json` | Schema snapshot of the messages used |
| `docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md` | Findings note and the QUEUE decision |
| `internal/codexwake/fakedaemon/fakedaemon.go`, `fakedaemon_test.go` | Fake daemon test harness (status only) |
| `internal/codexwake/protocol.go`, `client.go`, `client_test.go` | Wire types and the read-only status client |
| `internal/codexwake/fakecodex/fakecodex.go`, `fakecodex_test.go` | Fake `codex` executable test harness |
| `internal/codexwake/fakecodex/testdata/queue-help-0.177.3.txt` | Recorded `codex queue --help`, embedded by the fake |
| `internal/codexwake/queue.go`, `queue_test.go` | Binary lookup, capability probe, the `codex queue` runner |
| `internal/codexwake/bridge.go`, `bridge_test.go` | The state machine |
| `internal/codexwake/socket.go`, `socket_test.go` | Socket path lookup |
| `internal/cli/stophook.go`, `park.go`, `hookinput.go` | Shared wake text; park survives a wake turn |
| `internal/config/config.go` | `codex_wake` |
| `internal/mcpserver/wake.go`, `wake_test.go`, `server.go` | Activation checks, one bridge per process, `receive` signal |
| `docs/adr/0038-codex-wake-bridge.md`, docs, protocol text, skill | Task 8 |

---

### Task 1: Spike against the real daemon (go/no-go) (done)

**Done 2026-12-13. Outcome: QUEUE.** Commits de4ab81, 9b92eb0, 209e9db (recorder, schema, fixes), 9f6a26d (recorded frames and findings) and 0915caa (spike 7). As built, the recording and the schema are named for the daemon's version, not the CLI's: `internal/codexwake/testdata/spike-0.177.4.jsonl` and `internal/codexwake/testdata/schema/0.177.4/`. Spike 7 (`codex queue` without `--resume` on an unloaded thread) was added to Finding 12 after Step 7. The steps below are kept as the record of what was run; where they say `0.177.3` in a file name, read `0.177.4`.

Nothing after this task starts until its findings are in. The spike tries two ways to start a turn, `turn/start` over the control socket and `codex queue`, and ends in one of three outcomes (Step 7): QUEUE (stop for a re-plan), TURN/START (Tasks 2 to 8 as written), or STOP. It touches one thread only: a throwaway thread Eric opens for it. It never reads or writes another agent's thread.

**Files:**
- Create: `internal/codexwake/spike/main.go`, `internal/codexwake/spike/main_test.go`
- Create: `internal/codexwake/testdata/spike-0.177.3.jsonl`, `internal/codexwake/testdata/schema/0.177.3/`
- Create: `docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Produces: Findings 1 to 12 (numbered as below) that Tasks 2, 3 and 8 cite; the recorded frames Task 2's tests compare against.

- [x] **Step 1: MANUAL STEP FOR ERIC. Ask for it now, then continue with Steps 2 to 4 while waiting.**

Send Eric exactly this:

> Please open a throwaway Codex thread for the wake-bridge spike and leave it open and idle. In a new terminal run:
>
> `mkdir -p ~/agentbus-wake-spike && cd ~/agentbus-wake-spike && codex "Reply with the single word ready."`
>
> Accept the directory and hook trust prompts if Codex asks. Tell me when it shows "ready". I will ask you to type three more prompts in it, to tell me what the TUI shows each time, and near the end to close it and reopen it once. It may register on agentbus as `agentbus-wake-spike`; that is expected.

Do not proceed to Step 5 without his reply. Do not use any other thread.

- [x] **Step 2: Add the dependency**

Run: `go get github.com/coder/websocket@v1.8.16 && go mod tidy`
Expected: `go.mod` lists it under the direct requires; `make build` passes.

- [x] **Step 3: Write the spike's failing self-tests** (`main_test.go`)

The tests run the recorder against a stub in the test file: an `http.Server` on a Unix listener (directory from `os.MkdirTemp("/tmp", "abw")`; `t.TempDir()` paths exceed the 104-byte socket limit on macOS) whose handler calls `websocket.Accept(w, r, nil)` and answers the five methods. Skip on Windows.

| Test | Asserts |
|---|---|
| `TestRefusesThreadOutsideCwd` | stub's `thread/read` reports cwd `/elsewhere`; `run` returns an error naming both paths; the stub saw no `turn/start` |
| `TestNoTurnStartWithoutFire` | without `-fire` the stub saw no `turn/start` |
| `TestNoTurnStartWhenNotIdle` | with `-fire` and status `active`: no `turn/start`, error says "not idle" |
| `TestOnlyAllowedMethodsSent` | methods the stub saw are a subset of `initialize, initialized, thread/list, thread/loaded/list, thread/read, turn/start` |
| `TestFindsThreadByCwd` | no `-thread`: `thread/list` is sent with `{"cwd": DIR}`; two matches, or a match missing from `thread/loaded/list`, is an error |
| `TestRecordsUnloadedThreadReadOnly` | `-thread` naming a thread absent from the loaded list, no `-fire`: no error, the list and the `thread/read` reply are recorded; with `-fire`: an error and no `turn/start` |
| `TestRecordsAndRedacts` | stderr has `thread: <real id>`; output is JSONL, first line `dir":"http"` with `url`, `status`, `responseHeaders`; the home path, user name, the real thread id and `userAgent` value do not appear anywhere in the file |

- [x] **Step 4: Implement the recorder, run the self-tests**

`func run(ctx context.Context, o options, out io.Writer) error` and `main` in `internal/codexwake/spike/main.go`. Flags: `-cwd DIR` (required), `-thread ID`, `-out FILE` (required), `-socket PATH` (default: `socketPath` from `codex app-server daemon version`), `-url` (default `ws://localhost/`), `-listen 45s`, `-fire`.

- Dial: `websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: c})` where `c`'s `http.Transport.DialContext` dials `"unix"`, the socket path. `conn.SetReadLimit(16 << 20)`.
- Sequence: `initialize` (`clientInfo` `{"name":"agentbus-spike","version":"0"}`), `initialized`, `thread/loaded/list`, then `thread/list` by cwd when `-thread` is absent, `thread/read` of the one thread, cwd check (`filepath.EvalSymlinks` on both sides), listen for `-listen`, then with `-fire`: `thread/read`, and only if `idle`, `turn/start` with text `Agentbus wake spike: reply with the single word ok.` and `"turnTrigger":"agentbus"`; then read `thread/read` once a second and record frames until the status has been `idle` for 10 s or 120 s pass.
- Every frame both ways is one line `{"ms":N,"dir":"http|send|recv","frame":…}`. Redaction on write: home directory to `/home/user`, user name to `user`, the target thread id to `00000000-0000-7000-8000-000000000001`, other thread ids in `thread/loaded/list` to numbered fakes, `userAgent` to `redacted`.
- The real target thread id is printed once on stderr (`thread: <id>`), never into the output file: Step 5 passes it to `codex queue`. With `-thread` and no `-fire`, a thread missing from `thread/loaded/list` is recorded, not an error (Step 5 uses that for the closed-TUI check); `-fire` still refuses it.

Run: `go test ./internal/codexwake/spike/ -count=1`
Expected: FAIL before the implementation (`run` undefined), PASS after. Keep the pass output: Step 5 shows it to Eric.

- [x] **Step 5: Run against the real daemon (needs Eric's thread from Step 1)**

Tell Eric the self-test command and its result, then:

1. Read-only pass: `go run ./internal/codexwake/spike -cwd ~/agentbus-wake-spike -out /tmp/abw-1.jsonl -listen 60s`, and ask Eric to type `Say hi.` in the throwaway TUI as soon as it starts. If the handshake fails, vary `-url` and the dial options until it succeeds and record what was needed. If the thread can't be found by cwd, ask Eric for the throwaway thread's session id and pass `-thread`; the cwd check still applies.
2. Fire pass, once the TUI is idle again: the same command with `-fire -out internal/codexwake/testdata/spike-0.177.3.jsonl`. Ask Eric what the TUI showed: did the user message appear, and did the turn run and answer?
3. If the throwaway thread registered on agentbus, park it first (`agentbus park -as <its name>`) and note whether its file under `<data_directory>/park/` is still there after the fire pass.
4. Queue on the idle thread. Take the thread id from the recorder's stderr; every `codex queue` below uses that id and no other. Start the recorder read-only (`-listen 90s -out /tmp/abw-q1.jsonl`), then run `codex queue --thread <id> --message "Agentbus queue spike 1: reply with the single word ok."`. Record its exit code and output. Ask Eric what the TUI showed. When the thread is idle again, repeat with `--resume` and `spike 2` in the message (`/tmp/abw-q2.jsonl`).
5. Queue on a busy thread. Ask Eric to type `Run the shell command "sleep 45", then reply with the single word done.` While that turn runs, with the recorder listening (`-listen 120s -out /tmp/abw-q3.jsonl`), run `codex queue --thread <id> --message "Agentbus queue spike 3: reply with the single word ok."`. Ask Eric: did the message appear inside the running turn, as its own turn after "done", or not at all? Repeat once with `--resume` and `spike 4`.
6. Queue with the TUI closed. Ask Eric to quit the throwaway Codex. Run the queue command with `spike 5` and no `--resume`, then the recorder read-only with `-thread <id> -listen 60s -out /tmp/abw-q5.jsonl`. Repeat with `--resume` and `spike 6`. Then ask Eric to reopen the thread (`cd ~/agentbus-wake-spike && codex resume`, picking it) and say whether the queued messages ran, and when.
7. Tell Eric the spike is done and he can close the thread. Keep the `/tmp/abw-q*.jsonl` files out of the repository; the findings note quotes the lines it needs, redacted.

- [x] **Step 6: Snapshot the schema**

Run `codex app-server generate-json-schema --out "$(mktemp -d)"` and copy only these into `internal/codexwake/testdata/schema/0.177.3/`: `JSONRPCRequest.json`, `JSONRPCResponse.json`, `JSONRPCNotification.json`, `JSONRPCError.json`, `v1/InitializeParams.json`, `v1/InitializeResponse.json`, and from `v2/`: `ThreadLoadedListParams`, `ThreadLoadedListResponse`, `ThreadReadParams`, `ThreadReadResponse`, `TurnStartParams`, `TurnStartResponse`, `ThreadStatusChangedNotification`, `TurnStartedNotification`, `TurnCompletedNotification`.

- [x] **Step 7: Write the findings note and decide**

`docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md`, one short paragraph per finding, each citing line numbers in the recorded file:

- Finding 1: the WebSocket upgrade (URL, path, Host, subprotocol, auth).
- Finding 2: the `initialize` params the daemon requires, and whether frames carry a `jsonrpc` field.
- Finding 3: the TUI thread is in `thread/loaded/list`.
- Finding 4: which notifications a second client receives for that thread without `thread/resume` (`thread/status/changed`, `turn/started`, `turn/completed`), for the turn Eric typed and for the turn the spike started. Also a count of received frames by method that name any other thread: if the daemon sends every thread's events to every client, Task 3 passes `capabilities.optOutNotificationMethods` in `initialize`, listing every notification method recorded here except those three.
- Finding 5: a `turn/start` from the second client on the idle TUI thread starts a turn the TUI shows and runs (Eric's observation, quoted).
- Finding 6: `turnTrigger: "agentbus"` is accepted.
- Finding 7: `thread/read` reports `active` during a turn and `idle` after it, and how long after `turn/start` it first reads `active`.
- Finding 8: any server-to-client request (a frame with both `id` and `method`) the spike connection received.
- Finding 9: the park observation from Step 5.3, or "not observed".
- Finding 10: `codex queue` on the idle TUI thread, without and with `--resume`: exit code and output, whether a turn started and how long after the command, and whether the TUI showed and ran it (Eric's words).
- Finding 11: `codex queue` on the busy thread, without and with `--resume`: the message ran as its own turn after the running one, was injected into the running turn (steered), or was lost.
- Finding 12: `codex queue` with the TUI closed, without and with `--resume`: the command's result, whether the thread became loaded or a turn ran with no TUI open, and what happened to the queued messages when Eric reopened the thread.

**Outcome QUEUE (preferred; Eric's decision).** One variant of `codex queue` (without or with `--resume`; say which) meets all three: on the idle TUI thread it starts a turn (Finding 10), the TUI shows and runs that turn (Finding 10), and on the busy thread the message runs as its own turn after the running one, neither steered nor lost (Finding 11). Record its behavior on a thread whose TUI is closed (Finding 12), but don't fail it on that: a loaded thread that takes the turn while nobody watches still does the agent's work, and the TUI shows the turn when it reopens (coordinator ruling, 2026-12-12). **If a variant passes, stop after this task:** commit (Step 8), report Findings 10 to 12 to the coordinator, and start none of Tasks 2 to 8. The spec is then amended and those tasks re-planned.

**Outcome TURN/START.** No queue variant passes, and the criteria below hold: Tasks 2 to 8 run as written. The findings note says which queue criterion failed.

**Outcome STOP.** Neither passes: commit, report to Eric, build nothing else.

**Criteria for `turn/start`.** GO needs Findings 1, 2, 3, 5 and 7 to hold. **If the TUI doesn't show or run the turn started by the second client (Finding 5) and no queue variant passed, stop: commit the spike and the note, report to Eric, and build nothing else.** Stop and report the same way if `thread/read` never reflects a running turn and no status notification arrives (no way to know the thread is idle), or if a turn blocked waiting for an answer on the spike connection (Finding 8). Finding 4 does not gate: the bridge polls `thread/read` either way and uses notifications only to react sooner.

- [x] **Step 8: Read the recorded file for private data, then commit**

Read `spike-0.177.3.jsonl` in full; remove anything the redaction missed (paths, names, ids, account or model-provider details).

Run: `make verify`
Expected: `verify: OK`

```bash
git add go.mod go.sum internal/codexwake/spike internal/codexwake/testdata docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md
git commit -m "feat(codexwake): spike recorder, recorded daemon frames and findings (#77)"
```

---

### Task 2: Fake daemon test harness (status only)

**Files:**
- Create: `internal/codexwake/fakedaemon/fakedaemon.go`
- Test: `internal/codexwake/fakedaemon/fakedaemon_test.go`

**Interfaces:**
- Consumes: Findings 1, 2, 3 and 4; `internal/codexwake/testdata/spike-0.177.4.jsonl` (cited as `spike:N`).
- Produces (package `fakedaemon`):

```go
type RPCError struct{ Code int; Message string }

func Start(t testing.TB) *Daemon            // short socket dir under /tmp; t.Skip on Windows; cleanup stops it and removes the dir
func (d *Daemon) SocketPath() string
func (d *Daemon) AddThread(id, status string)   // status is a ThreadStatus type: idle, active, notLoaded, systemError, or any string
func (d *Daemon) RemoveThread(id string)        // the thread leaves thread/loaded/list and reads notLoaded
func (d *Daemon) SetStatus(id, status string)   // also sends thread/status/changed unless Notify(false)
func (d *Daemon) Notify(on bool)                // default true (Finding 4)
func (d *Daemon) FailInitialize(msg string)     // "" restores success
func (d *Daemon) FailRead(e *RPCError)          // thread/read answers with e until FailRead(nil)
func (d *Daemon) Requests(method string) []json.RawMessage
func (d *Daemon) Methods() []string             // every method received, in order, refused ones included
func (d *Daemon) Connections() int              // connections accepted so far
func (d *Daemon) DropConnections()              // listener stays up
func (d *Daemon) Stop()                         // closes listener and connections; leaves the socket file as a dead socket
func (d *Daemon) Restart()                      // listens again on the same path
func (d *Daemon) Send(frame string)             // raw frame to every connection
```

`RPCError` is the fake's own type: the fake must not import `codexwake`, whose in-package tests import the fake.

The fake answers `initialize`, `initialized`, `thread/loaded/list` and `thread/read`, and nothing else. Any other method (`turn/start`, `thread/resume`, …) gets an error with code -32601 and is still recorded in `Methods()`, so a test can prove the bridge never sent it. As the daemon does (Finding 2), the fake sends a `remoteControl/status/changed` notification after `initialize` and before the client's `initialized`, and no frame it sends has a `jsonrpc` field. `thread/read` of a thread that was never added answers with an error (code -32603, `no rollout found for thread id <id>`; the wording is the one `codex queue` printed for an unknown id, since the daemon's own reply to `thread/read` for an unknown id was not recorded). The fake never changes a status by itself: tests call `SetStatus`.

- [ ] **Step 1: Write the failing tests**

| Test | Asserts |
|---|---|
| `TestHandshakeMatchesRecorded` | a plain `websocket.Dial` to `ws://localhost/` over the socket connects with status 101 and no path, subprotocol or auth header (Finding 1, `spike:1`) |
| `TestResponsesMatchRecordedShapes` | for `initialize` (`spike:3`), `thread/loaded/list` (`spike:7`) and `thread/read` (`spike:9`): the fake's response has the same envelope keys and the same top-level `result` keys as the recorded one; `result.thread.status` is `{"type":"idle"}` for idle and carries `activeFlags` for active; no frame has a `jsonrpc` key |
| `TestNotificationBeforeInitialized` | a client that has sent only `initialize` receives the response and then a `remoteControl/status/changed` frame |
| `TestRequestBeforeInitializeRefused` | `thread/read` before `initialize` gets an error |
| `TestUnknownMethodRefusedAndRecorded` | `turn/start`, `thread/resume` and `nope` each get code -32601; `Methods()` lists all three |
| `TestSetStatusNotifies` | `SetStatus` sends `thread/status/changed` with `threadId` and `status` in the recorded shape (`spike:15`, `spike:18`); after `Notify(false)` it sends nothing and `thread/read` still reports the new status |
| `TestRemoveThreadReadsNotLoaded` | after `RemoveThread`: absent from `thread/loaded/list`, `thread/read` status `notLoaded` |
| `TestUnknownThreadReadErrors` | `thread/read` of an id never added: code -32603; `FailRead` overrides and `FailRead(nil)` restores |
| `TestLoadedListPaginates` | with 3 threads and `limit: 2`, the first page has `nextCursor` and the second has the rest |
| `TestDropStopRestart` | `DropConnections` ends the client's read with an error and a new dial works; after `Stop` a dial fails though the socket file exists; after `Restart` it works |
| `TestCleanupRemovesSocketDir` | after a subtest's cleanup, the socket directory is gone |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/codexwake/fakedaemon/ -count=1`
Expected: FAIL (package does not compile).

- [ ] **Step 3: Implement `fakedaemon.go`**

`http.Server` on `net.Listen("unix", path)` (directory from `os.MkdirTemp("/tmp", "abw")`: `t.TempDir()` paths exceed the 104-byte socket limit on macOS), handler `websocket.Accept(w, r, nil)`, one goroutine per connection reading with `conn.Read(ctx)` and writing `websocket.MessageText` frames under a per-connection mutex. All state behind one mutex.

- [ ] **Step 4: Run tests, race, verify, commit**

Run: `go test -race ./internal/codexwake/fakedaemon/ -count=1` then `make verify`
Expected: PASS, `verify: OK`

```bash
git add internal/codexwake/fakedaemon
git commit -m "test(codexwake): fake app-server daemon harness (#77)"
```

---

### Task 3: Read-only status client

**Files:**
- Create: `internal/codexwake/protocol.go`, `internal/codexwake/client.go`
- Test: `internal/codexwake/client_test.go`

**Interfaces:**
- Consumes: `fakedaemon` (Task 2); Findings 1, 2, 4, 7 and 8.
- Produces (package `codexwake`):

```go
type Status string // the ThreadStatus "type" verbatim
const (
	StatusIdle        Status = "idle"
	StatusActive      Status = "active"
	StatusNotLoaded   Status = "notLoaded"
	StatusSystemError Status = "systemError"
)
type RPCError struct{ Code int; Message string } // implements error

type DialOptions struct{ SocketPath, Version, ThreadID string }

func Dial(ctx context.Context, o DialOptions) (*Client, error)        // upgrade, initialize, initialized
func (c *Client) LoadedThreads(ctx context.Context) ([]string, error) // follows nextCursor
func (c *Client) ThreadStatus(ctx context.Context) (Status, error)    // thread/read of o.ThreadID
func (c *Client) Changed() <-chan struct{} // capacity 1; a token for each thread/status/changed naming o.ThreadID
func (c *Client) Done() <-chan struct{}    // closed when the connection has ended
func (c *Client) Close() error
```

Hand-written structs for these messages only; the snapshot in `testdata/schema/0.177.4` is the reference. No frame carries `jsonrpc`. `initialize` sends `clientInfo` `{"name":"agentbus","version":o.Version}` and `capabilities.optOutNotificationMethods` `["thread/goal/updated","account/updated","remoteControl/status/changed","thread/closed"]` (Finding 4). The spike did not send that field, so the client must work when the daemon ignores it: those notifications, and any other, are dropped on arrival. The client has no method that sends anything but `initialize`, `initialized`, `thread/loaded/list` and `thread/read`. `ThreadStatus` returns the status type verbatim, and an error when the response has no `thread.status.type` string.

- [ ] **Step 1: Write the failing tests**

| Test | Asserts |
|---|---|
| `TestDialInitializes` | the fake saw `initialize` with `clientInfo.name == "agentbus"` and the four opt-out methods, then `initialized`, in that order; neither frame has a `jsonrpc` key |
| `TestDialToleratesEarlyNotification` | `Dial` succeeds although the fake sends a notification before `initialized` (Finding 2) |
| `TestDialFailsWhenInitializeRefused` | `FailInitialize("nope")`: `Dial` returns an `*RPCError` containing "nope" and leaves no open connection |
| `TestDialNoListener` | after `Stop()`: `Dial` returns an error within 2 s |
| `TestLoadedThreadsFollowsCursor` | 3 threads, fake page size 2: all 3 returned |
| `TestThreadStatus` | table: `idle`, `active`, `notLoaded`, `systemError`, `weird` each come back verbatim |
| `TestThreadStatusMalformed` | `Send`-scripted responses with no `thread`, no `status`, or a numeric `type`: an error, never `""` with a nil error |
| `TestThreadStatusRPCError` | `FailRead(&RPCError{-32603,"no rollout"})`: `errors.As` finds an `*RPCError` with that message |
| `TestChangedCoalesces` | five `SetStatus` calls with no reader leave one token; a status change for another thread leaves none; a `turn/started` frame for the thread leaves none |
| `TestClientSendsOnlyAllowedMethods` | after every exported method has been called once, the fake's `Methods()` is a subset of `initialize, initialized, thread/loaded/list, thread/read` |
| `TestClientSurvivesLargeFrame` (Review Focus 6) | `Send` a 1 MiB notification, then `ThreadStatus` succeeds on the same connection |
| `TestClientIgnoresUnknownAndServerRequests` (Review Focus 6) | `Send` an unknown notification and `{"id":99,"method":"item/commandExecution/requestApproval","params":{}}`: the fake receives no frame with `id` 99, and `ThreadStatus` still succeeds |
| `TestRequestTimeoutClosesConnection` | the fake never answers `thread/read`: the call returns an error after the request timeout (test-shortened) and `Done()` closes |
| `TestCloseEndsDone` | `Close()` closes `Done()`; a later call returns an error, not a hang |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/codexwake/ -run 'TestDial|TestLoaded|TestThreadStatus|TestChanged|TestClient|TestRequestTimeout|TestClose' -count=1`
Expected: FAIL (undefined: `Dial`).

- [ ] **Step 3: Implement**

`websocket.Dial(ctx, "ws://localhost/", &websocket.DialOptions{HTTPClient: …})` with a transport whose `DialContext` dials `"unix"`, `o.SocketPath` (the spike recorder in `internal/codexwake/spike/main.go` has a working dial to copy from); `conn.SetReadLimit(16 << 20)`. One reader goroutine routes responses by id to waiting callers and turns `thread/status/changed` for `o.ThreadID` into `Changed()` tokens; writes go through one mutex (`conn.Write(ctx, websocket.MessageText, b)`). A frame with both `id` and `method` is a server request: never answer it, log its method once at warn. The request timeout is a package variable (`requestTimeout = 10 * time.Second`) the test shortens. `Close` uses `conn.CloseNow()`.

- [ ] **Step 4: Run tests, race, verify, commit**

Run: `go test -race ./internal/codexwake/ -count=1` then `make verify`
Expected: PASS, `verify: OK`

```bash
git add internal/codexwake/protocol.go internal/codexwake/client.go internal/codexwake/client_test.go
git commit -m "feat(codexwake): read-only thread status client over the control socket (#77)"
```

---

### Task 4: Fake `codex` and the `codex queue` runner

**Files:**
- Create: `internal/codexwake/fakecodex/fakecodex.go`, `internal/codexwake/fakecodex/fakecodex_test.go`
- Create: `internal/codexwake/fakecodex/testdata/queue-help-0.177.3.txt`
- Create: `internal/codexwake/queue.go`
- Test: `internal/codexwake/queue_test.go`

**Interfaces:**
- Consumes: the spec's "The wake command" and "When `codex queue` fails"; Finding 12 (spike 7's output line); the exit codes in the spec's "Protocol and CLI facts".
- Produces (package `fakecodex`, a test harness):

```go
const StdoutQueued = "Queued message 00000000-0000-7000-8000-0000000000aa for thread %s.\n" // spike 7's line; %s is the thread passed
const StderrNoRollout = "Error: failed to queue session message: thread/queue/add failed: failed to read thread: invalid thread-store request: no rollout found for thread id %s (code -32603)\n"
const StderrUsage = "error: unexpected argument found\n\nUsage: codex queue --thread <THREAD> --message <TEXT>\n"

type QueueCall struct{ Thread, Message string }

func Install(t testing.TB) *Fake          // writes an executable `codex` /bin/sh script into a new temp dir; t.Skip on Windows
func (f *Fake) Dir() string               // the directory to put on PATH
func (f *Fake) Path() string              // Dir()/codex
func (f *Fake) InstallManaged(codexHome string) string // a second copy at codexHome/packages/app-server-daemon/current/bin/codex with the same control files; returns its path
func (f *Fake) SetHelp(stdout string, exit int)          // default: the recorded help, 0
func (f *Fake) SetQueue(exit int, stdout, stderr string) // default: 0, StdoutQueued, ""
func (f *Fake) SetQueueDelay(d time.Duration)            // the queue call sleeps this long first
func (f *Fake) Calls() [][]string         // arguments of every invocation, in order
func (f *Fake) QueueCalls() []QueueCall   // the accepted queue invocations
func (f *Fake) MaxConcurrent() int        // the most invocations that ran at the same time
```

The script accepts two argument shapes and nothing else: `queue --help`, and `queue --thread=<v> --message=<v> --resume` in that order. Every other invocation (no arguments, `queue` with a missing or extra flag, the space-separated forms, `exec resume`, …) prints `StderrUsage` and exits 2, as `codex` did for a missing or unknown flag. Every invocation is recorded, refused ones included. Arguments are recorded one invocation per line, joined by the 0x1F byte, so a message with spaces survives. A delayed call ends in `exec sleep`, so killing the recorded pid kills the whole fake.

- Produces (package `codexwake`):

```go
var (
	ErrCodexNotFound    = errors.New("codex not found")
	ErrQueueUnsupported = errors.New("codex queue not supported")
	ErrInvalidThreadID  = errors.New("session key is not a Codex thread id")
	ErrInvalidText      = errors.New("invalid wake text")
)

// ValidThreadID reports whether id is a canonical lower-case UUID:
// 8-4-4-4-12 hex digits.
func ValidThreadID(id string) bool

type Outcome int
const (
	OutcomeQueued   Outcome = iota + 1 // exit 0
	OutcomeFailed                      // a non-zero exit other than 2, or the process could not start
	OutcomeRejected                    // exit 2: the arguments were rejected
	OutcomeUnknown                     // timed out, cancelled or killed: the message may be stored
)
type Result struct {
	Outcome        Outcome
	ExitCode       int    // -1 when there is none
	Stdout, Stderr string // each capped at 1024 bytes
	Confirmed      bool   // stdout contains "Queued message "
	Duration       time.Duration
}

type Codex struct{ /* path; one mutex */ }

// FindCodex returns the first binary that passes the probe: `codex` on PATH,
// then <codex home>/packages/app-server-daemon/current/bin/codex, where
// <codex home> is $CODEX_HOME, else ~/.codex.
func FindCodex(ctx context.Context) (*Codex, error)
func (c *Codex) Path() string

// Queue runs `codex queue --thread=<threadID> --message=<text> --resume`.
// The error is non-nil only when the input is refused and nothing ran.
func (c *Codex) Queue(ctx context.Context, threadID, text string) (Result, error)
```

Probe: `<path> queue --help`, 5 s timeout (`probeTimeout`, a package variable). A binary passes when that exits 0 and its stdout contains `--thread`, `--message` and `--resume`. `FindCodex` returns `ErrCodexNotFound` when neither candidate is a regular executable file, and `ErrQueueUnsupported` when at least one exists and none passes.

`Queue` refuses, without running anything: a `threadID` that fails `ValidThreadID` (`ErrInvalidThreadID`); a `text` that is empty, longer than 4096 bytes, not valid UTF-8, does not begin with `Agentbus: `, or contains a byte below 0x20 or 0x7F (`ErrInvalidText`). Otherwise it runs the binary with exactly the four arguments, through `exec.CommandContext` (no shell), with the process's own environment and working directory, `Stdin` nil (the child reads the null device), `Stdout` and `Stderr` set to capped buffers, a 60 s timeout (`queueTimeout`, a package variable), and `WaitDelay` 2 s. Calls on one `Codex` run one at a time. Outcome by exit: 0 `OutcomeQueued`; 2 `OutcomeRejected`; any other exit code and a start error `OutcomeFailed`; a timeout, a cancelled context or a signal `OutcomeUnknown`.

State (second run, overlap, leftovers): the runner keeps no state and writes no file. Running it twice queues two messages, and each becomes a turn: not running it twice is the bridge's job (Task 6). A killed command may leave its message stored in Codex's queue store; the runner reports `OutcomeUnknown` and never cleans that store.

- [ ] **Step 1: Record the help fixture**

Run: `codex queue --help > internal/codexwake/fakecodex/testdata/queue-help-0.177.3.txt` (it prints help and does nothing else). Check that the file names `--thread`, `--message` and `--resume` and holds no path under a home directory. If the installed CLI is not 0.177.3, name the file for its version and say so in the commit message.

- [ ] **Step 2: Write the fake's failing tests** (`fakecodex_test.go`; the harness is code and gets its own tests)

| Test | Asserts |
|---|---|
| `TestFakeHelpIsRecorded` | `codex queue --help` run through `os/exec`: exit 0, stdout equals the fixture; `SetHelp("x", 3)` changes both |
| `TestFakeQueueDefault` | the accepted shape: exit 0, stdout is `StdoutQueued` with the thread passed; `QueueCalls()` has the thread and a message with spaces, parentheses and a comma intact |
| `TestFakeScriptedOutcomes` | `SetQueue(1, "", fmt.Sprintf(StderrNoRollout, id))`: exit 1 and that stderr; `SetQueue(0, "", "warning: resume failed\n")`: exit 0 and that stderr |
| `TestFakeRejectsUnknownShapes` | table: no arguments; `queue`; `queue --thread=x --message=y` (no `--resume`); `queue --thread x --message y --resume` (space forms); `queue --thread=x --message=y --resume --remote=z`; `exec resume --last`: each exits 2 with `StderrUsage`, appears in `Calls()`, and is absent from `QueueCalls()` |
| `TestFakeDelayAndKill` | `SetQueueDelay(5 s)`: the call is still running after 100 ms; killing the process ends it within 1 s and leaves no child |
| `TestFakeMaxConcurrent` | two overlapping delayed calls: `MaxConcurrent() == 2`; two in sequence: 1 |
| `TestFakeInstallManaged` | the managed copy runs and records into the same `Calls()` |

- [ ] **Step 3: Write the runner's failing tests** (`queue_test.go`; every test sets `PATH` and `CODEX_HOME` with `t.Setenv` to temp directories, so the real `codex` and the real Codex home are never reached)

| Test | Asserts |
|---|---|
| `TestValidThreadID` | true for `01a26b37-207a-77d2-b3c9-388a0ed1051e`-shaped ids (use `00000000-0000-7000-8000-000000000001`); false for upper-case hex, 35 and 37 characters, no hyphens, a hyphen in the wrong place, `""`, `-`, `--resume`, `my-thread`, an id with a trailing newline or space |
| `TestQueueArgv` (Review Focus 3) | `Calls()` has one entry, exactly `queue`, `--thread=<id>`, `--message=<text>`, `--resume`; a text with spaces, parentheses, a comma and a channel named `-x` inside it is one argument |
| `TestQueueRefusesBadInput` (Review Focus 3) | each invalid thread id from `TestValidThreadID`, and texts: empty, `hello`, `Agentbus:no space`, one with a newline, one with a tab, 4097 bytes, invalid UTF-8: the matching sentinel error, and `Calls()` stays empty |
| `TestQueueOutcomes` (Review Focus 4) | table: exit 0 with `StdoutQueued` gives `OutcomeQueued`, `Confirmed`; exit 0 with other stdout gives `OutcomeQueued`, not `Confirmed`; exit 0 with a stderr warning keeps the stderr; exit 1 with `StderrNoRollout` gives `OutcomeFailed`, `ExitCode` 1; exit 2 gives `OutcomeRejected`; exits 3 and 127 give `OutcomeFailed` |
| `TestQueueStartFailure` | the binary is removed after `FindCodex`: `OutcomeFailed`, `ExitCode` -1, no panic |
| `TestQueueTimeoutIsUnknown` (Review Focus 4) | `queueTimeout` shortened to 100 ms, fake delayed 5 s: `OutcomeUnknown` within 3 s, and the fake's process is gone |
| `TestQueueCancelKillsChild` | cancel the context mid-run: returns within 3 s with `OutcomeUnknown`; the fake's process is gone |
| `TestQueueOutputCapped` | the fake prints 1 MiB on both streams: the call returns, and `Stdout` and `Stderr` are 1024 bytes each |
| `TestQueueChildGetsNoStdin` | a fake variant that reads stdin to its end before exiting returns at once |
| `TestQueueSerializes` | two concurrent `Queue` calls on one `Codex` with a 100 ms delay: `MaxConcurrent() == 1` |
| `TestFindCodexOnPath` | the fake's `Dir()` on `PATH`: `Path()` is the fake |
| `TestFindCodexManagedFallback` | `PATH` without `codex`, `CODEX_HOME` holding `InstallManaged`: `Path()` is the managed copy |
| `TestFindCodexSkipsUnsupportedPathBinary` | the `PATH` fake's help lacks `--resume`, the managed one is the default: `Path()` is the managed copy |
| `TestFindCodexNotFound` | neither exists: `errors.Is(err, ErrCodexNotFound)` |
| `TestFindCodexUnsupported` | table over the only binary's help: exit 0 without `--resume`; without `--thread`; without `--message`; exit 2; a help that hangs (`probeTimeout` shortened): each `errors.Is(err, ErrQueueUnsupported)` |
| `TestFindCodexProbeDoesNotQueue` | after `FindCodex`, `Calls()` holds only `queue --help` and `QueueCalls()` is empty |

- [ ] **Step 4: Run to see them fail**

Run: `go test ./internal/codexwake/fakecodex/ -count=1 && go test ./internal/codexwake/ -run 'TestValidThreadID|TestQueue|TestFindCodex' -count=1`
Expected: FAIL (the packages do not compile).

- [ ] **Step 5: Implement `fakecodex.go`, then `queue.go`**

- [ ] **Step 6: Run tests, race, verify, commit**

Run: `go test -race ./internal/codexwake/... -count=1` then `make verify`
Expected: PASS, `verify: OK`

```bash
git add internal/codexwake/fakecodex internal/codexwake/queue.go internal/codexwake/queue_test.go
git commit -m "feat(codexwake): codex queue runner and a fake codex for its tests (#77)"
```

---

### Task 5: One source for the wake text; a park survives a wake turn

**Files:**
- Modify: `internal/cli/stophook.go` (`stopReason`, :57), `internal/cli/park.go` (`UnparkHook`, :62), `internal/cli/hookinput.go` (`HookInput`, :14)
- Test: `internal/cli/stophook_test.go`, `internal/cli/park_test.go`

**Interfaces:**
- Produces (package `cli`):

```go
// WakeMatch is the wake predicate of `agentbus wait -as as` with no filter.
func WakeMatch(b *bus.Bus, as string) func(bus.Message) bool   // parkedMatch(b, as, nil)

// IdleWakePrompt is the text of the turn the Codex wake bridge queues for as,
// or "" when it must not wake now.
func IdleWakePrompt(b *bus.Bus, cfg config.Config, as string) string
```

`IdleWakePrompt` is `""` when `b.DrainSilencesStop(as)`, when `as` has no live session (`b.SessionLive`), on any error, and when no unreceived message passes `WakeMatch`. A status nudge alone is never a prompt. Otherwise it is the nudge (when `statusNudge` gives one), a space, and the head with channels: `Agentbus: N new message(s) for <as> on <channels>. Call receive (ack the previous batch) and handle what concerns you.` with no trailing space and no "background wait" tail. Every result begins with `Agentbus: ` (the nudge does too), which the runner in Task 4 requires.

`stopReason` and `IdleWakePrompt` build the head through one unexported helper; `stopReason`'s output does not change by a byte. `HookInput` gains `Prompt string` (`json:"prompt"`). `UnparkHook` returns without unparking when `hi.Prompt`, trimmed, starts with `Agentbus: ` and ends with `Call receive (ack the previous batch) and handle what concerns you.` (my call, Review Focus 1). Any other prompt, and an absent one, unparks as today.

- [ ] **Step 1: Write the failing tests**

| Test | Asserts |
|---|---|
| `TestIdleWakePromptText` | one DM pending, `StatusStaleMinutes` 0: result `== "Agentbus: 1 new message(s) for Sam on dm/Sam. Call receive (ack the previous batch) and handle what concerns you."` |
| `TestIdleWakePromptMatchesStopReasonHead` | with `StatusStaleMinutes` 0, `strings.HasPrefix(stopReason(b, cfg, as, true), IdleWakePrompt(b, cfg, as)+" Then, except on Codex")` |
| `TestIdleWakePromptIncludesNudge` | no status set, default config, one DM: starts with `Agentbus: you have no status; call set_status. Agentbus: 1 new message(s)` |
| `TestIdleWakePromptNudgeAloneIsEmpty` | no status, no messages: `""` |
| `TestIdleWakePromptOwnMessages` | the identity's own channel message: `""` |
| `TestIdleWakePromptParked` | parked: a channel message gives `""`; a DM gives a prompt naming only `dm/<as>` |
| `TestIdleWakePromptNoLiveSession` | subscribed name with no live row and a pending message: `""` |
| `TestIdleWakePromptDrain` | draining and replied ready: `""` (set the drain up as `TestStopHookDuringDrain`, `stophook_test.go:316`, does) |
| `TestIdleWakePromptAfterReceive` | pending message, then `Receive` without ack: `""` (an unacked batch does not count) |
| `TestIdleWakePromptHasNoControlBytes` | for each case above that gives a prompt: no byte below 0x20, no 0x7F, at most 4096 bytes |
| `TestUnparkHookIgnoresWakePrompt` (Review Focus 1) | parked; `UnparkHook` with `hi.Prompt` set to an `IdleWakePrompt` result, with and without the nudge prefix: still parked. With `hi.Prompt == "fix the build"`, `"Agentbus: hello"` or empty: unparked |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/cli/ -run 'TestIdleWakePrompt|TestUnparkHookIgnoresWakePrompt' -count=1`
Expected: FAIL (undefined: `IdleWakePrompt`).

- [ ] **Step 3: Implement the three changes above**

- [ ] **Step 4: Run the package, verify, commit**

Run: `go test ./internal/cli/ -count=1` then `make verify`
Expected: PASS with the existing Stop hook and golden tests unchanged; `verify: OK`

```bash
git add internal/cli/stophook.go internal/cli/park.go internal/cli/hookinput.go internal/cli/stophook_test.go internal/cli/park_test.go
git commit -m "refactor(cli): share the wake text with the Codex bridge; a wake turn keeps a park (#77)"
```

---

### Task 6: Bridge state machine

**Files:**
- Create: `internal/codexwake/bridge.go`
- Test: `internal/codexwake/bridge_test.go`

**Interfaces:**
- Consumes: `Dial`, `Client`, `Status`, `RPCError` (Task 3); `ValidThreadID`, `Result`, `Outcome`, the sentinel errors (Task 4); `fakedaemon` (Task 2).
- Produces:

```go
type Queuer interface {
	Queue(ctx context.Context, threadID, text string) (Result, error) // *Codex implements it
}

type Timing struct {
	Settle, Poll, WokenPoll, WokenGrace time.Duration
	BackoffMin, BackoffMax              time.Duration // daemon connection
	QueueBackoffMin, QueueBackoffMax    time.Duration // failed commands
	MaxWakes                            int
}
func DefaultTiming() Timing // 2s, 5s, 1s, 30s, 1s, 60s, 5s, 10m, 3

type Deps struct {
	As, ThreadID string
	Find   func(ctx context.Context) (Queuer, error)  // codex lookup and probe
	Dial   func(ctx context.Context) (*Client, error)
	Wait   func(ctx context.Context) error // nil: a message as would be woken for is unreceived; blocks until then
	Prompt func() string                   // the turn text now, or "" for "do not wake now"
	Log    *slog.Logger
	Timing Timing
}
func New(d Deps) *Bridge
// Run returns "" when ctx is done, or the reason the bridge turned itself
// off. The connection is closed and no command is running when it returns.
func (b *Bridge) Run(ctx context.Context) (off string)
func (b *Bridge) NoteReceive() // the agent's receive succeeded: clears the loop guard
```

The algorithm (signatures and tests don't fix it, so it is stated here). Every wait below also ends on `ctx.Done()` (return `""`) and on the client's `Done()` (go to Connect).

0. **Preflight.** `ValidThreadID(ThreadID)` must hold, or return `session key is not a Codex thread id` without dialing or looking anything up. Then `Find`: on `ErrCodexNotFound` return `codex not found`, on `ErrQueueUnsupported` return `codex queue not supported`, on any other error return `codex lookup failed` and log the error.
1. **Connect.** `Dial`. On error wait the connection backoff (starts at `BackoffMin`, doubles to `BackoffMax`, resets on a successful dial) and retry. Then `LoadedThreads` must contain `ThreadID`; if not, keep the connection and re-check at the same backoff.
2. **Armed.** `Wait(ctx)`. On an error other than cancellation, wait `Poll` and retry.
3. **Settle.** Wait `Settle`.
4. **Evaluate.** If the loop guard is tripped, wait for `NoteReceive`, then go to 2. `text := Prompt()`; if `""`, wait `Poll` and go to 2. Read `ThreadStatus` (this is the read immediately before the command; nothing may wait between the two):
   - `idle`: `Queue(ctx, ThreadID, text)`, then by result:
     - `OutcomeQueued`: count one wake, reset the command backoff, log one info line (`codex wake queued`, with `as`, `exit`, `ms`, `confirmed`), go to 5. If `Confirmed` is false or `Stderr` is not empty, also log one warning (once per distinct cause).
     - `OutcomeUnknown`, and any `Outcome` value not listed here: count one wake, log a warning, go to 5. Never run the command again for this idle period: the message may be stored.
     - `OutcomeFailed`: count nothing. Wait the command backoff (starts at `QueueBackoffMin`, doubles to `QueueBackoffMax`) and go to 2. Log one warning with the exit code and stderr on the first failure of a run, and one info line when a later command is accepted.
     - `OutcomeRejected`: return `codex queue rejected the arguments`, after one warning with the stderr.
     - a non-nil error (the runner refused the text): one warning, wait the command backoff, go to 2.
   - `active`, `systemError`, or any other value: no command. Wait for a `Changed()` token or `Poll`, then repeat 4. `systemError` and unrecognized values are logged once each.
   - `notLoaded`, or an `*RPCError` from the read: no command, ever. Go to the re-check in 1.
5. **Woken.** The idle period is spent. Read `ThreadStatus` every `WokenPoll` and on each `Changed()` token until `active` has been seen and then `idle`, or until `WokenGrace` has passed with only `idle` seen (the turn ended inside a poll gap or never ran; the loop guard bounds repeats). Then go to 2.
6. **Loop guard.** A counted wake increments a counter; `NoteReceive` zeroes it. At `MaxWakes` the bridge logs one warning and stops firing until `NoteReceive`.

Logging: one line per state change (unreachable, connected, thread not loaded, system error, unknown status, command failing, command recovered, guard tripped, guard cleared) keyed so repeats are silent, plus the one line per wake above.

State (second run, overlap, leftovers): all of it is in memory. One goroutine runs the commands, so two never overlap. A second command for the thread needs step 5 to finish first. A restarted process starts from zero and may wake once more for messages the old process already woke for; Task 7's `Owns` check covers two live processes.

- [ ] **Step 1: Write the failing tests**

Test timing: `Timing{Settle: 20ms, Poll: 50ms, WokenPoll: 10ms, WokenGrace: 150ms, BackoffMin: 10ms, BackoffMax: 40ms, QueueBackoffMin: 30ms, QueueBackoffMax: 120ms, MaxWakes: 3}`. A test double supplies `Wait` and `Prompt` from one settable pending count (`Prompt` returns `"Agentbus: wake N"`). A second double implements `Queuer`: it records each call and its start and end, returns a scripted `Result`, and by default sets the fake daemon's thread `active` as a queued turn would. "Never" means not within 10 × `Settle`; "eventually" means within 2 s. Every test also asserts that the fake daemon's `Methods()` is a subset of `initialize, initialized, thread/loaded/list, thread/read`, and that no two `Queue` calls overlapped.

| Test | Asserts |
|---|---|
| `TestWakesOnceForIdleThread` | pending 1, thread idle: eventually exactly one `Queue` call with text `"Agentbus: wake 1"` and the bridge's thread id; never a second while the fake stays `active` |
| `TestSecondWakeNeedsActiveThenIdle` | after the first wake, `SetStatus(idle)` with messages still pending: eventually a second call |
| `TestBurstGivesOneTurn` | pending goes 1, 2, 3 inside `Settle`: one call, text `"Agentbus: wake 3"` |
| `TestNoFireWhileActiveThenFiresOnIdle` | thread `active`, pending 1: never; `SetStatus(idle)`: eventually one |
| `TestNoFireWhenThreadTurnsActiveDuringSettle` (Review Focus 2) | `SetStatus(active)` inside the settle window: never a call |
| `TestNoFireWhenPromptEmptyAfterSettle` (Review Focus 2) | pending set to 0 inside the settle window: never; pending 1 again: eventually one |
| `TestSystemErrorNeverWoken` | `systemError`: never, one log record; `SetStatus(idle)`: eventually one |
| `TestUnknownStatusNeverWoken` | status `weird`: never, one log record |
| `TestNotLoadedNeverQueues` (Review Focus 5) | thread loaded, then `RemoveThread` with pending 1: never a call; `AddThread(idle)`: eventually one |
| `TestThreadReadErrorNeverQueues` (Review Focus 5) | `FailRead` with pending 1: never a call; `FailRead(nil)`: eventually one |
| `TestThreadNotLoadedBacksOffAndRecovers` | thread absent at start: never, `Connections() == 1`, one log record; `AddThread(idle)`: eventually one call |
| `TestPollOnlyMode` | `Notify(false)`: a thread going `active` then `idle` is still woken within 2 s |
| `TestWokenGraceRearms` | the `Queuer` leaves the thread `idle`: a second call comes no sooner than `WokenGrace` after the first, and the total stops at 3 |
| `TestLoopGuardStopsAndResumes` | cycle idle/active with pending kept at 1 and no `NoteReceive`: exactly 3 calls, one warning; `NoteReceive()`: a fourth follows the next idle |
| `TestQueueFailedBacksOff` (Review Focus 4) | `OutcomeFailed` twice, then `OutcomeQueued`: the failures don't count toward the loop guard, attempts are at least `QueueBackoffMin` apart, one warning and one recovery line, and one wake is recorded in the end |
| `TestQueueFailedForeverIsQuiet` (Review Focus 4) | `OutcomeFailed` always, for 500 ms: at most 6 calls and exactly one warning |
| `TestQueueRejectedTurnsBridgeOff` (Review Focus 4) | `OutcomeRejected`: `Run` returns `codex queue rejected the arguments` after exactly one call, with the connection closed |
| `TestQueueUnknownCountsAsWake` (Review Focus 4) | `OutcomeUnknown` with the thread left `idle`: no second call before `WokenGrace`, and three such results trip the loop guard |
| `TestUnrecognizedOutcomeCountsAsWake` | a `Result` with `Outcome` 0 or 99 is handled as `OutcomeUnknown` |
| `TestUnconfirmedQueueLogsWarning` | `OutcomeQueued` with `Confirmed` false, and with a non-empty `Stderr`: the wake is counted and one warning is logged for each |
| `TestRefusedTextNeverRuns` | the `Queuer` returns `ErrInvalidText`: one warning, a retry no sooner than `QueueBackoffMin`, no wake counted |
| `TestInvalidThreadIDTurnsBridgeOff` (Review Focus 3) | `ThreadID` `my-thread` and `--resume`: `Run` returns `session key is not a Codex thread id`; `Find` was not called and `Connections() == 0` |
| `TestFindFailureTurnsBridgeOff` | `Find` returns `ErrCodexNotFound`, `ErrQueueUnsupported`, and another error: `Run` returns `codex not found`, `codex queue not supported`, `codex lookup failed`; `Connections() == 0` |
| `TestReconnectAfterDrop` | `DropConnections()`: `Connections()` reaches 2 and a later message still wakes |
| `TestDaemonDownBacksOffQuietly` (Review Focus 4) | `Stop()` before `Run` (dead socket file): over 300 ms at most 12 dial attempts (count them in the `Dial` dep) and exactly one "unreachable" log record; `Restart()`: eventually connected and waking |
| `TestInitializeFailureBacksOffQuietly` (Review Focus 4) | `FailInitialize("unsupported")`: same bounds; clearing it recovers |
| `TestRunStopsOnCancel` | cancel while armed, settling, woken, disconnected, and inside a `Queue` call that blocks until its context ends: `Run` returns `""` within 1 s each time, the fake sees the connection close, and the blocked call saw its context cancelled |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/codexwake/ -run 'TestWakes|TestSecondWake|TestBurst|TestNoFire|TestSystemError|TestUnknownStatus|TestNotLoaded|TestThreadRead|TestThreadNotLoaded|TestPollOnly|TestWokenGrace|TestLoopGuard|TestQueueFailed|TestQueueRejected|TestQueueUnknown|TestUnrecognized|TestUnconfirmed|TestRefusedText|TestInvalidThreadID|TestFindFailure|TestReconnect|TestDaemonDown|TestInitializeFailure|TestRunStops' -count=1`
Expected: FAIL (undefined: `New`).

- [ ] **Step 3: Implement `bridge.go` as the algorithm above**

One goroutine; no shared state except the guard counter and the `NoteReceive` signal (a capacity-1 channel plus an atomic counter).

- [ ] **Step 4: Run tests 20 times under race, verify, commit**

Run: `go test -race ./internal/codexwake/ -count=20` then `make verify`
Expected: PASS every run, `verify: OK`

```bash
git add internal/codexwake/bridge.go internal/codexwake/bridge_test.go
git commit -m "feat(codexwake): wake bridge state machine around codex queue (#77)"
```

---

### Task 7: Config key, activation and wiring into `agentbus mcp`

**Files:**
- Modify: `internal/config/config.go` (`Config` :18, after `UpgradeDrainMinutes` :75; `Default` :82), `internal/config/config_test.go`
- Modify: `docs/install.md` (after the `upgrade_drain_minutes` paragraph, :522), `docs/configuration-proposal.md` (table, after :65)
- Create: `internal/codexwake/socket.go`, `internal/codexwake/socket_test.go`
- Create: `internal/mcpserver/wake.go`, `internal/mcpserver/wake_test.go`
- Modify: `internal/mcpserver/server.go` (`newServer` :400, register handler after `applyPersistent` :540, receive handler :646, `Run` :742)

**Interfaces:**
- Consumes: `codexwake.New`, `Deps`, `DefaultTiming`, `Dial`, `FindCodex`, `ValidThreadID` (Tasks 3, 4, 6); `cli.WakeMatch`, `cli.IdleWakePrompt` (Task 5).
- Produces:

```go
// package config
// Config.CodexWake bool `json:"codex_wake"`; Default().CodexWake == true

// package codexwake
// SocketPath is the daemon's control socket: $CODEX_HOME (else ~/.codex)
// /app-server-control/app-server-control.sock when that is a socket; otherwise
// socketPath from `<codex> app-server daemon version`, run at most once per
// process with a 5 s timeout. An error means no socket.
func SocketPath(ctx context.Context) (string, error)

// package mcpserver
type wakeManager struct{ /* at most one bridge */ }
func newWakeManager(ctx context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger) *wakeManager
func newServer(exit context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger, wake *wakeManager) *mcp.Server // was four parameters
func (m *wakeManager) registered(name, parent, sessionKey, client string) // never blocks
func (m *wakeManager) received(as string)
func (m *wakeManager) stop() // cancels the bridge, which kills a running command, and waits for it

// wakeOff is why the bridge is off for this register, or "".
func wakeOff(cfg config.Config, goos, client, name, parent, sessionKey string) string
```

`wakeOff` reasons, in this order, exact strings: `codex_wake is false`, `not supported on windows`, `client is not Codex` (client `!= "codex-mcp-client"`), `subagent identity` (`parent != ""` or `/` in the name), `no session key`, `session key is not a Codex thread id` (`!codexwake.ValidThreadID`). The socket lookup and the bridge's own preflight run in the bridge goroutine, because they run commands: reasons `no daemon socket`, and whatever `Bridge.Run` returns (`codex not found`, `codex queue not supported`, `codex lookup failed`, `codex queue rejected the arguments`). Each off decision logs one info line `codex wake off` with `as` and `reason`.

`registered` rules: a register with `parent != ""` changes nothing. The same `(name, sessionKey)` as the running bridge changes nothing, including when that bridge has turned itself off (it is not restarted by a repeat register). Anything else stops the running bridge, then starts a new one if `wakeOff` is `""`. The bridge's deps:

- `Find`: the `wakeFindCodex` seam (below), which wraps `codexwake.FindCodex` and returns the `*Codex` as a `Queuer`, or its error unchanged.
- `Wait`: `b.Wait(ctx, as, nil, false, cli.WakeMatch(b, as), 0)`, mapping "returned messages" to `nil`.
- `Prompt`: `""` unless `b.Owns(as)`; else `cli.IdleWakePrompt(b, cfg, as)`. `Owns` keeps a second `agentbus mcp` that briefly shares the thread (a restart overlap) from firing too.
- `Dial`: `codexwake.Dial(ctx, DialOptions{SocketPath, Version, ThreadID: sessionKey})`.

`server.go`: `newServer` takes the manager (nil in `NewServer` :177, so the TUI and existing tests are unaffected; nil methods are no-ops). The register handler calls `registered(reg.Sender, in.Parent, in.SessionKey, clientName)` after `applyPersistent`. The receive handler calls `received(in.As)` only when `ReceiveContext` returned no error (my call: a failed `receive` must not clear the loop guard); `received` clears the guard only when `as` is the running bridge's identity. `Run` creates the manager with its `ctx` and defers `stop()` after the `b.Close` defer, so the bridge and any `codex queue` child are gone before the bus closes.

State (second run, overlap, leftovers): the bridge writes nothing to disk and nothing to the database, so a restarted process starts clean and may wake once more for the same unreceived messages. An overlapping process is held off by `Owns`. A crash leaves a closed socket connection and, at worst, one `codex queue` child that finishes on its own within its timeout and whose message, if stored, runs as one turn.

- [ ] **Step 1: Write the failing config test** `TestCodexWake` (`config_test.go`)

Asserts: no file gives `true`; `{}` gives `true`; `{"codex_wake": false}` gives `false`; `{"codex_wake": null}`, `{"codex_wake": "no"}` and `{"codex_wake": 0}` each fail with an error naming `codex_wake`.

Run: `go test ./internal/config/ -run TestCodexWake -count=1`
Expected: FAIL (`unknown field "codex_wake"`).

- [ ] **Step 2: Add the field, with a comment, and the default; document it**

`docs/install.md`, new paragraph after :522's: "`codex_wake` (default true) lets agentbus start a turn in an idle Codex thread when a message arrives for its agent (see [Codex idle wake](#codex-idle-wake)). `false` turns that off for every `agentbus mcp` started afterwards; running ones keep their setting until restarted." `docs/configuration-proposal.md`: a row `codex_wake | true | N/A | true / false | Start a turn in an idle Codex thread when a message arrives (macOS and Linux, Codex app-server daemon)`. Task 8 writes the section the link points to.

Run: `go test ./internal/config/ -count=1`
Expected: PASS.

- [ ] **Step 3: Write the failing wiring tests**

Seams in `wake.go`: `wakeGOOS = runtime.GOOS`, `wakeSocketPath = codexwake.SocketPath`, `wakeFindCodex` (a `func(context.Context) (codexwake.Queuer, error)` whose default wraps `codexwake.FindCodex`; it is not `FindCodex` itself, which returns `*Codex`), `wakeTiming = codexwake.DefaultTiming`. Tests set short timing, point `wakeSocketPath` at a `fakedaemon`, set `wakeFindCodex` to return a recording `Queuer` double (as in Task 6) unless the test names `fakecodex`, in which case the default stays, connect with `mcp.NewClient(&mcp.Implementation{Name: "codex-mcp-client", Version: "0.177.3"}, nil)` over in-memory transports (as `TestRegisterRecordsClientInfoFromInitialize`, `server_test.go:1220`, does, but building the server with `newServer(ctx, b, cfg, log, mgr)` and a manager from `newWakeManager`, because `NewServer` passes a nil manager), register with `session_key` `00000000-0000-7000-8000-000000000001`, which the fake has loaded and idle, and set `StatusStaleMinutes` to 0 unless the test is about the nudge.

| Test | Asserts |
|---|---|
| `TestSocketPath` (`socket_test.go`; skips on Windows; `CODEX_HOME` is a directory from `os.MkdirTemp("/tmp", "abw")`, because the fixed suffix is 43 bytes of the 104-byte socket path limit) | `CODEX_HOME` pointing at a dir with a listening socket at the fixed relative path: that path; a regular file there and no `codex` on `PATH`: an error; the fallback command runs at most once across two calls (seam for the command runner) |
| `TestWakeOffReasons` | table over `wakeOff`: each input gives its exact reason, including session keys `abc`, `-x` and an upper-case UUID for `session key is not a Codex thread id`; the all-good input gives `""` |
| `TestWakeOffMakesNoConnectionAndNoCommand` | for `codex_wake` false, client `claude-code`, a subagent register, a keyless register, a non-UUID key, `wakeGOOS = "windows"`, a missing socket, and `wakeFindCodex` returning each of its two sentinel errors: a DM arrives, the double records no `Queue` call, the fake daemon's `Connections()` stays 0 (the missing-socket and lookup cases never dial either), and the log has exactly one `codex wake off` record, with that case's reason |
| `TestWakeFiresForDM` | another identity sends a DM: eventually one `Queue` call with the session key as thread and text `== "Agentbus: 1 new message(s) for <as> on dm/<as>. Call receive (ack the previous batch) and handle what concerns you."`; the receiver's cursor and pending batch are unchanged (a following `receive` returns the DM) |
| `TestWakeRunsCodexQueue` (Review Focus 3) | with the real `codexwake.FindCodex` and a `fakecodex` on `PATH` (`CODEX_HOME` set to an empty temp dir): a DM gives exactly one fake invocation besides the probe, with arguments `queue`, `--thread=<session key>`, `--message=<that text>`, `--resume` |
| `TestWakeOwnMessagesNeverFire` | the identity sends to its own subscribed channel: never |
| `TestWakeParkedOnlyDMs` | parked: a channel message never fires; a DM fires once; still parked afterwards |
| `TestWakeDrainSilences` | drain started and the identity replied ready (set up as `TestStopHookDuringDrain`, `internal/cli/stophook_test.go:316`, does): a DM never fires |
| `TestWakeReceiveClearsLoopGuard` | three wakes with no `receive` stop the bridge; a failed `receive` (bad ack token) does not resume it; a successful `receive` as another identity of the process (a subagent) does not; a successful `receive` as the bridge's identity does |
| `TestWakeReregisterKeepsOneBridge` | the same register twice: `Connections() == 1` and the lookup ran once |
| `TestWakeRejectedStaysOffOnReregister` | the double returns `OutcomeRejected`: one `codex wake off` record; the same register again starts nothing; a register with a new session key starts a new bridge |
| `TestWakeRenameRestartsBridge` | `rename=true` to a new name: the first connection closes, and a DM to the new name fires with the new name in the text; a DM to the old name never fires |
| `TestWakeNewSessionKeyRebinds` (Review Focus 5) | `m.registered("Sam", "", key2, codex)` after `key1`: the `key1` bridge's connection closes; a wake names thread `key2`, never `key1` |
| `TestWakeKeylessReregisterStops` (Review Focus 5) | a keyless register of the same name: the connection closes, a DM never fires, one `no session key` record |
| `TestWakeSecondProcessDoesNotFire` | two servers on one bus, the second registers the same name and key and takes the identity: a DM gives one `Queue` call in total, from the owner |
| `TestWakeRegisterDoesNotBlock` | `wakeSocketPath` and `wakeFindCodex` each block for 1 s: the `register` call returns in under 300 ms |
| `TestWakeToolCallsDoNotWaitOnCommand` | the double's `Queue` blocks: `receive` and `send` on the same server still return in under 300 ms |
| `TestWakeStopWaits` | `m.stop()` during a blocked `Queue` call: that call's context is cancelled, and `stop` returns only after the bridge goroutine ended (the fake saw the close); a later bus close is clean under `-race` |

Run: `go test ./internal/mcpserver/ -run Wake -count=1 && go test ./internal/codexwake/ -run TestSocketPath -count=1`
Expected: FAIL (undefined: `newWakeManager`, `SocketPath`).

- [ ] **Step 4: Implement `socket.go`, `wake.go` and the three `server.go` call sites**

`SocketPath`'s fallback runs the binary `FindCodex` would pick, with the same capture-and-timeout rules as the runner (no shell, stdin closed, output captured).

- [ ] **Step 5: Run tests, race, the whole gate, commit**

Run: `go test -race ./internal/mcpserver/ -run Wake -count=5 && go test -race ./internal/codexwake/... -count=1 && go test ./internal/config/ -count=1` then `make verify` (its `vet-cross` step proves the Windows build compiles with the bridge present and off)
Expected: PASS, `verify: OK`

```bash
git add internal/config/config.go internal/config/config_test.go docs/install.md docs/configuration-proposal.md internal/codexwake/socket.go internal/codexwake/socket_test.go internal/mcpserver/wake.go internal/mcpserver/wake_test.go internal/mcpserver/server.go
git commit -m "feat(mcp): codex_wake key; start the Codex wake bridge after register (#77)"
```

---

### Task 8: ADR 0038, protocol text, skill, docs, live check

**Files:**
- Create: `docs/adr/0038-codex-wake-bridge.md`
- Modify: `docs/adr/0012-stop-hook-and-idle-wake.md` (append an amendment; change nothing above it)
- Modify: `internal/cli/identity.go` (`protocol`, the sentence wrapped across :368-369), `internal/cli/stophook.go` (comment at :89), `internal/cli/skills/using-agentbus/SKILL.md` (:329-333; :388 stays)
- Modify: `internal/cli/testdata/install_golden/*` (regenerated), `internal/cli/cli_test.go` (`TestIdentityLineIsPrescriptive`, :124)
- Modify: `docs/install.md` (:662-664, :900, new section "Codex idle wake", live check after the "Live verification: Claude Code and Codex" block that starts at :789), `README.md` (:108-109)
- Modify: `docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md` (status line; the open questions become decisions)
- Modify: `docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md` (append the live-check observations, Step 10)

The line numbers are from 2026-12-13, before Task 7 added a paragraph to install.md; find each passage by its text.

**Interfaces:**
- Consumes: the findings note (Task 1), Eric's answers to the spec's two open questions, the values as built (Tasks 3 to 7).

- [ ] **Step 1: Pin the new protocol sentence first**

In `internal/cli/cli_test.go` (`TestIdentityLineIsPrescriptive`), add to the expected strings: `On Codex, never run a background wait: when Codex runs its app-server` (the start of the new sentence).

Run: `go test ./internal/cli/ -run TestIdentityLineIsPrescriptive -count=1`
Expected: FAIL (the text is not there yet).

- [ ] **Step 2: Change the agent-facing text** (exact copy)

`identity.go`, replace `Codex has no idle wake: rely on receive at the end of each task.` with:

> On Codex, never run a background wait: when Codex runs its app-server daemon (macOS and Linux), agentbus starts a turn for you when a message arrives while you are idle, and that turn tells you to call receive; otherwise Codex has no idle wake, so rely on receive at the end of each task.

The `Except on Codex, keep a background "agentbus wait …"` line and the Stop hook tail stay as they are. `stophook.go:89` comment becomes: `// ADR 0025: one tail for every harness. Codex runs no background wait; its idle wake is the app-server bridge (ADR 0038).`

`SKILL.md` :329-333, replace the paragraph's last sentence (`Codex has no idle wake … the Stop hook.`) with:

> On Codex, skip it: Codex reads background shells only when the model asks. When Codex runs its app-server daemon (macOS and Linux), agentbus starts a turn in your idle thread when a message arrives. The turn's prompt begins with "Agentbus:" and tells you to call `receive`: do that, handle what concerns you, and stop. After three such turns with no `receive` in between, agentbus stops waking you until you call it. Without the daemon, or on Windows, Codex has no idle wake: rely on `receive` after each task and the Stop hook.

`SKILL.md` :388 keeps "(except on Codex)". If the loop guard as built is not 3, the skill says the built number.

- [ ] **Step 3: Regenerate the golden files and read the diff**

Run: `go test ./internal/cli/ -run Golden -update-golden -count=1 && git --no-pager diff --stat internal/cli/testdata`
Expected: only skill and protocol text hashes or bodies change. Then `go test ./internal/cli/ -count=1` passes.

- [ ] **Step 4: Write ADR 0038** in the form of ADR 0037

- Status: Accepted (approved by Eric 2026-12-12; mechanism decided 2026-12-13). Issue #77. Amends ADR 0012 ("Codex has no idle wake") for Codex with the app-server daemon.
- Context: three sentences from the spec's Intent, and links to the spec, this plan and the findings note.
- **Human decisions**, labeled as such and dated: (1) 2026-12-12: on by default, with an off switch (`codex_wake` and parking); this replaces the "Opt-in" acceptance criterion in issue #77's text. (2) 2026-12-12: the bridge runs inside each Codex thread's own `agentbus mcp` process. (3) 2026-12-12: spike both `turn/start` and `codex queue`, and prefer `codex queue` if it passes; it passed (Findings 10 and 11). (4) 2026-12-13: the wake is `codex queue --thread <id> --message <text> --resume`, always with `--resume`, with the reason and the cost from the spec. (5) and (6): Eric's answers to the spec's two open questions, with the date he gave them. If either is still open, stop and ask before writing the ADR.
- **Implementation rulings (not human decisions)**: the spec's "My call" items (the session key must be a canonical UUID; never fire at a thread that is not loaded; the status read before the command and the accepted residual of one stale turn; the loop guard; a wake turn does not lift a park; the binary lookup order and the `queue --help` probe; the exit-code table, including that a timeout counts as a wake) and this plan's: values as built (settle, poll, grace, backoffs, timeout, guard count); a successful `receive` is what clears the guard; `thread/read` polling is the status source and notifications only shorten the wait; the bridge never answers a server request; socket path lookup order; hand-written protocol structs with a schema snapshot; the `=` argument forms; a peer's automatic reply gets no mechanism of its own (the per-agent loop guard and ordinary message semantics, as on the other harnesses).
- Consequences: one daemon connection per Codex thread, and one short-lived `codex` process per wake; nothing on Windows, without the daemon, or for a thread the daemon has unloaded (unless decision 5 says otherwise); a custom `CODEX_HOME` that the MCP server's environment doesn't carry leaves the bridge off; the wake appears in the transcript as a user message; if a human prompt wins the race, the wake runs as one extra turn after theirs; a message stored by a command that then failed may run later as a late wake turn.

- [ ] **Step 5: Amend ADR 0012**

Append `## Amendment (2026-12-13)`: Codex gets an idle wake through `codex queue` and its app-server daemon (ADR 0038, #77) on macOS and Linux; "Codex has no idle wake" still holds on Windows and without the daemon; Codex still runs no background `wait`; the Stop hook is unchanged. Text above stays as written.

- [ ] **Step 6: Update install.md and the README**

- `docs/install.md`, the paragraph `Codex does not wake an idle session … not sooner.` (:662-664): replace with two sentences pointing at the new section.
- New section `## Codex idle wake` (the anchor Task 7 links to): what it does; when it is active (the spec's conditions, including macOS and Linux only and a `codex` with `queue`); the command it runs; the off switch (`codex_wake: false`, and `agentbus park` for everything but DMs); what the turn looks like (the fixed text); limits (loop guard at 3, no wake when the thread is active, in `systemError` or not loaded, a thread unloaded about 60 s after its last client left, a custom `CODEX_HOME`); where it logs (the agentbus log, `codex wake` lines, with each `codex wake off` reason listed).
- `Codex has no idle wake.` (:900) becomes `Codex runs neither; see [Codex idle wake](#codex-idle-wake).`
- Live check, after the "Live verification: Claude Code and Codex" block (:789), titled "**Live verification: Codex idle wake.**", as numbered steps:
  1. Start Codex in a repository and let the agent register. Wait until it is idle. From another agent, send it a DM. Within about 10 seconds Codex takes one turn that begins with `Agentbus: 1 new message(s)` and calls `receive`. It takes no second turn. The agentbus log has one `codex wake queued` line.
  2. Give Codex a prompt that runs for a while (for example a 45-second shell command) and send a DM during it. The Stop hook delivers it at the end of the turn, and no extra turn follows.
  3. Run `agentbus park -as <name>`, then send a channel message (no turn) and a DM (one turn). Afterwards the agent is still parked: a second channel message starts no turn.
  4. Quit the TUI and send a DM within 30 seconds: the turn runs with no TUI open, and `codex resume` shows it. Quit again, wait two minutes, and send a DM: nothing runs, and the agent gets the message when its next session starts.
  5. Set `codex_wake: false`, restart Codex, repeat step 1: no turn starts, and the log says `codex wake off` with `codex_wake is false`.
- `README.md` :108-109: "**Codex** doesn't wake an idle session when a background command finishes, so agentbus queues the turn itself through Codex's app-server daemon (macOS and Linux)." Leave the screenshots and their captions alone.
- Every claim written here is checked against the code or the findings note, not memory. No hostnames, user names, thread ids or paths under a home directory.

- [ ] **Step 7: Update the spec**

The status line becomes `Status: approved by Eric 2026-12-12, amended 2026-12-13 (ADR 0038).` The "Open questions for Eric" section is replaced by his two answers, added to "Decisions made by Eric" as human decisions 5 and 6.

- [ ] **Step 8: Verify and commit**

Run: `make verify`
Expected: `verify: OK`

```bash
git add docs/adr/0038-codex-wake-bridge.md docs/adr/0012-stop-hook-and-idle-wake.md internal/cli/identity.go internal/cli/stophook.go internal/cli/skills/using-agentbus/SKILL.md internal/cli/testdata/install_golden internal/cli/cli_test.go docs/install.md README.md docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md
git commit -m "docs: Codex wake bridge in ADR 0038, the protocol text, the skill and install.md (#77)"
```

- [ ] **Step 9: MANUAL STEP FOR ERIC: the live check**

Build (`make build`) and tell Eric the bridge is ready for the live check in `docs/install.md` ("Live verification: Codex idle wake"), with the `make verify` result, the fake-harness self-test commands and their results (`go test ./internal/codexwake/fakedaemon/ ./internal/codexwake/fakecodex/ -count=1`), and the Task 6 and Task 7 race-run results. The installed binary must be the new build and Codex must be restarted to load it. Ask him to report, for each of the five steps, what the TUI showed. Do not push or release.

- [ ] **Step 10: Record what the live check observed, then stop**

Append `## Live check (date)` to the findings note with the four things the spec lists as not observed, each read from the agentbus log's `codex wake` lines or from Eric's report: how long `codex queue --resume` ran and whether its output had `Queued message`; any warning it printed; whether a park survived the queued wake turn (step 3); and anything a stored item did on a later load, or "not observed". If a park did not survive, or step 2 produced an extra turn, stop and report to Eric before committing anything else: that is a defect, not a note.

Run: `make verify`
Expected: `verify: OK`

```bash
git add docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md
git commit -m "docs(codexwake): live-check observations for the wake bridge (#77)"
```

Report the result of the check and stop.
