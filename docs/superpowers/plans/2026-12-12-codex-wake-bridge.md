# Codex Wake Bridge (#77) Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An idle Codex agent with unreceived agentbus messages gets one turn, started through the Codex app-server daemon, whose prompt tells it to call `receive`.

**Architecture:** A new leaf package `internal/codexwake` holds a small JSON-RPC client (WebSocket over the daemon's Unix control socket) and a bridge state machine. `internal/mcpserver` starts one bridge per process after a successful top-level `register` from Codex and injects the bus-side functions (what to wait for, what text to send), which `internal/cli` exports from the Stop hook's code so the wake text has one source. `codexwake` imports neither `bus` nor `cli`.

**Tech Stack:** Go 1.27, pure Go (`CGO_ENABLED=0`), `github.com/coder/websocket` v1.8.16 (new dependency; `go list -m -versions` on 2026-12-12), `github.com/modelcontextprotocol/go-sdk` v1.8.0, `modernc.org/sqlite`. Codex 0.177.3 app-server protocol.

**Spec:** `docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md` (approved by Eric, commit bed8a7e). Its decisions are frozen. Read it before any task.

**Amendment (2026-12-12, Eric's answers after the first draft):**

- **Human decision:** spike both mechanisms and prefer `codex queue`. Codex 0.177.3 has `codex queue --thread <THREAD> --message <TEXT> [--resume]` ("Queue a message for an existing session"). Task 1 tests it beside `turn/start`. If it passes, execution stops after Task 1: the spec is amended to shell out to `codex queue` with the fixed prompt, and Tasks 2 to 8 are re-planned. If it doesn't, Tasks 2 to 8 run as written.
- **My call (not a human decision), confirmed acceptable by Eric:** a peer's automatic reply needs no mechanism of its own. The per-agent loop guard plus ordinary message semantics (own messages never wake; a handed-out batch doesn't count) give parity with the other harnesses.
- Eric accepted that the spike thread loads the global hooks and may register on the real bus as `agentbus-wake-spike`, and that a custom `CODEX_HOME` is a documented limit.

## Global Constraints

- Work lands directly on `main`, one commit per task, no push. Stage only the files the task names.
- Done gate for every task: `make verify`. Show its result before claiming done. Run the task's own tests first, and `go test -race ./internal/codexwake/... -count=1` for Tasks 2, 3, 6 and 7 (`-race ./internal/mcpserver/ -run Wake` for Task 7).
- Pure Go, `CGO_ENABLED=0`. The only new dependency is `github.com/coder/websocket`. It must build for every release target (`make vet-cross`).
- On Windows the bridge compiles but is off. No build tags: Unix-socket code compiles on Windows, the activation check refuses there, and tests that listen on a Unix socket skip there.
- No new long-lived process, file or install step. No pidfile. The bridge never calls `GuardWaits` or `GuardUpgrade` on the shared bus.
- The bridge never writes to the MCP stream, never blocks a tool call, and never acks or moves a cursor. `Bus.Wait` is its only read of messages.
- Protocol methods the bridge may send: `initialize`, `initialized`, `thread/loaded/list`, `thread/read`, `turn/start`. Never `thread/resume`, `thread/start`, `turn/steer`, `turn/interrupt`, `codex exec resume` or `--last`. `codex queue` is run in Task 1 only, and only with the throwaway thread's id.
- `turn/start` carries `threadId`, one text input and `turnTrigger`. No model, sandbox, approval or other parameter.
- Wake text, fixed except for the name and counts: `Agentbus: N new message(s) for <as> on <channels>. Call receive (ack the previous batch) and handle what concerns you.` No subjects, senders or content.
- Config key `codex_wake`, default `true`. Codex client name `codex-mcp-client`.
- Builder's values (the spec leaves them open): settle delay 2 s, status poll 5 s, poll after a wake 1 s, grace after a wake 15 s, backoff 1 s doubling to 60 s, loop guard 3 wakes, request timeout 10 s, read limit 16 MiB.
- Tests never touch the real bus or the real daemon: `t.TempDir()` data directories and the fake daemon only. Task 1 is the only task that talks to the real daemon.
- Log lines: one per state change, never one per attempt. Bridge-off reasons at info level.
- American English. Search with `rg` and an explicit path. The repository is public: nothing committed may contain a home path, a user name, a real thread id or account details.

## Review Focus

1. **A wake turn lifts a park.** Codex's source on `main` runs `UserPromptSubmit` for every admitted user-input turn and passes the text as `prompt` (codex-rs `hooks/src/events/user_prompt_submit.rs`); that hook is `agentbus unpark`. Not verified on 0.177.3 for a turn a second client starts (Finding 9 may settle it). If it holds, a parked agent woken by one DM would then be woken by every channel message. Expected: a park survives a wake turn. The guard is harmless if the hook doesn't fire. Test in Task 4.
2. **Activity inside the settle window.** The human starts a turn, or the agent calls `receive`, between the first message and the fire. Expected: no `turn/start`, and nothing injected into the human's turn. Tests in Task 6.
3. **Frames the bridge doesn't expect.** A notification larger than the library's 32768-byte default read limit, unknown methods, or a server-to-client request (approvals exist in `ServerRequest.json`). Expected: the connection stays up and no request is ever answered. Tests in Task 3.
4. **The daemon says no.** `turn/start` returns an error, `initialize` fails after a Codex update, or a dead socket file is left behind. Expected: quiet backoff, one log line, no retry storm, no effect on tool calls. Tests in Task 6.
5. **The session key changes under a running process.** `/clear` or `/new` gives the conversation a new thread id, or a keyless re-register clears the key. Expected: the bridge follows the new thread or stops; it never fires at the old one. Tests in Task 7.

## File Structure

| File | Responsibility |
|---|---|
| `internal/codexwake/spike/main.go`, `main_test.go` | Task 1 recorder for the real daemon; stays as the tool to re-record on a new Codex version |
| `internal/codexwake/testdata/spike-0.177.3.jsonl` | Recorded handshake and frames, redacted |
| `internal/codexwake/testdata/schema/0.177.3/*.json` | Schema snapshot of the messages used |
| `docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md` | Findings note and go/no-go |
| `internal/codexwake/fakedaemon/fakedaemon.go`, `fakedaemon_test.go` | Fake daemon test harness |
| `internal/codexwake/protocol.go`, `client.go`, `client_test.go` | Wire types and the JSON-RPC client |
| `internal/codexwake/bridge.go`, `bridge_test.go` | The state machine |
| `internal/codexwake/socket.go`, `socket_test.go` | Socket path lookup |
| `internal/cli/stophook.go`, `park.go`, `hookinput.go` | Shared wake text; park survives a wake turn |
| `internal/config/config.go` | `codex_wake` |
| `internal/mcpserver/wake.go`, `wake_test.go`, `server.go` | Activation checks, one bridge per process, `receive` signal |
| `docs/adr/0038-codex-wake-bridge.md`, docs, protocol text, skill | Task 8 |

---

### Task 1: Spike against the real daemon (go/no-go)

Nothing after this task starts until its findings are in. The spike tries two ways to start a turn, `turn/start` over the control socket and `codex queue`, and ends in one of three outcomes (Step 7): QUEUE (stop for a re-plan), TURN/START (Tasks 2 to 8 as written), or STOP. It touches one thread only: a throwaway thread Eric opens for it. It never reads or writes another agent's thread.

**Files:**
- Create: `internal/codexwake/spike/main.go`, `internal/codexwake/spike/main_test.go`
- Create: `internal/codexwake/testdata/spike-0.177.3.jsonl`, `internal/codexwake/testdata/schema/0.177.3/`
- Create: `docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Produces: Findings 1 to 12 (numbered as below) that Tasks 2, 3 and 8 cite; the recorded frames Task 2's tests compare against.

- [ ] **Step 1: MANUAL STEP FOR ERIC. Ask for it now, then continue with Steps 2 to 4 while waiting.**

Send Eric exactly this:

> Please open a throwaway Codex thread for the wake-bridge spike and leave it open and idle. In a new terminal run:
>
> `mkdir -p ~/agentbus-wake-spike && cd ~/agentbus-wake-spike && codex "Reply with the single word ready."`
>
> Accept the directory and hook trust prompts if Codex asks. Tell me when it shows "ready". I will ask you to type three more prompts in it, to tell me what the TUI shows each time, and near the end to close it and reopen it once. It may register on agentbus as `agentbus-wake-spike`; that is expected.

Do not proceed to Step 5 without his reply. Do not use any other thread.

- [ ] **Step 2: Add the dependency**

Run: `go get github.com/coder/websocket@v1.8.16 && go mod tidy`
Expected: `go.mod` lists it under the direct requires; `make build` passes.

- [ ] **Step 3: Write the spike's failing self-tests** (`main_test.go`)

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

- [ ] **Step 4: Implement the recorder, run the self-tests**

`func run(ctx context.Context, o options, out io.Writer) error` and `main` in `internal/codexwake/spike/main.go`. Flags: `-cwd DIR` (required), `-thread ID`, `-out FILE` (required), `-socket PATH` (default: `socketPath` from `codex app-server daemon version`), `-url` (default `ws://localhost/`), `-listen 45s`, `-fire`.

- Dial: `websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: c})` where `c`'s `http.Transport.DialContext` dials `"unix"`, the socket path. `conn.SetReadLimit(16 << 20)`.
- Sequence: `initialize` (`clientInfo` `{"name":"agentbus-spike","version":"0"}`), `initialized`, `thread/loaded/list`, then `thread/list` by cwd when `-thread` is absent, `thread/read` of the one thread, cwd check (`filepath.EvalSymlinks` on both sides), listen for `-listen`, then with `-fire`: `thread/read`, and only if `idle`, `turn/start` with text `Agentbus wake spike: reply with the single word ok.` and `"turnTrigger":"agentbus"`; then read `thread/read` once a second and record frames until the status has been `idle` for 10 s or 120 s pass.
- Every frame both ways is one line `{"ms":N,"dir":"http|send|recv","frame":…}`. Redaction on write: home directory to `/home/user`, user name to `user`, the target thread id to `00000000-0000-7000-8000-000000000001`, other thread ids in `thread/loaded/list` to numbered fakes, `userAgent` to `redacted`.
- The real target thread id is printed once on stderr (`thread: <id>`), never into the output file: Step 5 passes it to `codex queue`. With `-thread` and no `-fire`, a thread missing from `thread/loaded/list` is recorded, not an error (Step 5 uses that for the closed-TUI check); `-fire` still refuses it.

Run: `go test ./internal/codexwake/spike/ -count=1`
Expected: FAIL before the implementation (`run` undefined), PASS after. Keep the pass output: Step 5 shows it to Eric.

- [ ] **Step 5: Run against the real daemon (needs Eric's thread from Step 1)**

Tell Eric the self-test command and its result, then:

1. Read-only pass: `go run ./internal/codexwake/spike -cwd ~/agentbus-wake-spike -out /tmp/abw-1.jsonl -listen 60s`, and ask Eric to type `Say hi.` in the throwaway TUI as soon as it starts. If the handshake fails, vary `-url` and the dial options until it succeeds and record what was needed. If the thread can't be found by cwd, ask Eric for the throwaway thread's session id and pass `-thread`; the cwd check still applies.
2. Fire pass, once the TUI is idle again: the same command with `-fire -out internal/codexwake/testdata/spike-0.177.3.jsonl`. Ask Eric what the TUI showed: did the user message appear, and did the turn run and answer?
3. If the throwaway thread registered on agentbus, park it first (`agentbus park -as <its name>`) and note whether its file under `<data_directory>/park/` is still there after the fire pass.
4. Queue on the idle thread. Take the thread id from the recorder's stderr; every `codex queue` below uses that id and no other. Start the recorder read-only (`-listen 90s -out /tmp/abw-q1.jsonl`), then run `codex queue --thread <id> --message "Agentbus queue spike 1: reply with the single word ok."`. Record its exit code and output. Ask Eric what the TUI showed. When the thread is idle again, repeat with `--resume` and `spike 2` in the message (`/tmp/abw-q2.jsonl`).
5. Queue on a busy thread. Ask Eric to type `Run the shell command "sleep 45", then reply with the single word done.` While that turn runs, with the recorder listening (`-listen 120s -out /tmp/abw-q3.jsonl`), run `codex queue --thread <id> --message "Agentbus queue spike 3: reply with the single word ok."`. Ask Eric: did the message appear inside the running turn, as its own turn after "done", or not at all? Repeat once with `--resume` and `spike 4`.
6. Queue with the TUI closed. Ask Eric to quit the throwaway Codex. Run the queue command with `spike 5` and no `--resume`, then the recorder read-only with `-thread <id> -listen 60s -out /tmp/abw-q5.jsonl`. Repeat with `--resume` and `spike 6`. Then ask Eric to reopen the thread (`cd ~/agentbus-wake-spike && codex resume`, picking it) and say whether the queued messages ran, and when.
7. Tell Eric the spike is done and he can close the thread. Keep the `/tmp/abw-q*.jsonl` files out of the repository; the findings note quotes the lines it needs, redacted.

- [ ] **Step 6: Snapshot the schema**

Run `codex app-server generate-json-schema --out "$(mktemp -d)"` and copy only these into `internal/codexwake/testdata/schema/0.177.3/`: `JSONRPCRequest.json`, `JSONRPCResponse.json`, `JSONRPCNotification.json`, `JSONRPCError.json`, `v1/InitializeParams.json`, `v1/InitializeResponse.json`, and from `v2/`: `ThreadLoadedListParams`, `ThreadLoadedListResponse`, `ThreadReadParams`, `ThreadReadResponse`, `TurnStartParams`, `TurnStartResponse`, `ThreadStatusChangedNotification`, `TurnStartedNotification`, `TurnCompletedNotification`.

- [ ] **Step 7: Write the findings note and decide**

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

- [ ] **Step 8: Read the recorded file for private data, then commit**

Read `spike-0.177.3.jsonl` in full; remove anything the redaction missed (paths, names, ids, account or model-provider details).

Run: `make verify`
Expected: `verify: OK`

```bash
git add go.mod go.sum internal/codexwake/spike internal/codexwake/testdata docs/superpowers/specs/2026-12-12-codex-wake-spike-findings.md
git commit -m "feat(codexwake): spike recorder, recorded daemon frames and findings (#77)"
```

---

### Task 2: Fake daemon test harness

**Files:**
- Create: `internal/codexwake/fakedaemon/fakedaemon.go`
- Test: `internal/codexwake/fakedaemon/fakedaemon_test.go`

**Interfaces:**
- Consumes: Findings 1, 2 and 4; `internal/codexwake/testdata/spike-0.177.3.jsonl`.
- Produces (package `fakedaemon`):

```go
type RPCError struct{ Code int; Message string }
type TurnStart struct{ ThreadID, Text, Trigger, TurnID string; Steered bool }

func Start(t testing.TB) *Daemon            // short socket dir under /tmp; t.Skip on Windows; cleanup stops it and removes the dir
func (d *Daemon) SocketPath() string
func (d *Daemon) AddThread(id, status string)   // status is a ThreadStatus type: idle, active, notLoaded, systemError, or any string
func (d *Daemon) RemoveThread(id string)
func (d *Daemon) SetStatus(id, status string)   // also sends thread/status/changed unless Notify(false)
func (d *Daemon) Notify(on bool)                // default from Finding 4
func (d *Daemon) OnTurnStart(f func(threadID, text string) (turnID string, err *RPCError))
func (d *Daemon) FailInitialize(msg string)     // "" restores success
func (d *Daemon) Requests(method string) []json.RawMessage
func (d *Daemon) TurnStarts() []TurnStart
func (d *Daemon) Connections() int              // connections accepted so far
func (d *Daemon) DropConnections()              // listener stays up
func (d *Daemon) Stop()                         // closes listener and connections; leaves the socket file as a dead socket
func (d *Daemon) Restart()                      // listens again on the same path
func (d *Daemon) Send(frame string)             // raw frame to every connection
```

`RPCError` is the fake's own type: the fake must not import `codexwake`, whose in-package tests import the fake.

Default `turn/start` behavior mirrors the daemon: on an `idle` thread it sets the thread `active`, sends `turn/started`, and returns a new `turn-N`; on an `active` thread it **steers**: returns the running turn's id and records `Steered: true`. On an unknown thread it returns an `RPCError`. It never ends a turn by itself: tests call `SetStatus(id, "idle")`.

- [ ] **Step 1: Write the failing tests**

| Test | Asserts |
|---|---|
| `TestHandshakeMatchesRecorded` | a `websocket.Dial` built from Finding 1 connects; a dial that violates Finding 1 (wrong path or missing subprotocol, when Finding 1 names one) is refused |
| `TestResponsesMatchRecordedShapes` | for `initialize`, `thread/loaded/list`, `thread/read` and `turn/start`: the fake's response has the same envelope keys and the same top-level `result` keys as the recorded response, and `result.thread.status` has the recorded shape (`{"type":"idle"}`; `active` carries `activeFlags`) |
| `TestRequestBeforeInitializeRefused` | `thread/read` before `initialize` gets an error |
| `TestSetStatusNotifies` | `SetStatus` sends `thread/status/changed` with `threadId` and `status`; after `Notify(false)` it sends nothing and `thread/read` still reports the new status |
| `TestTurnStartOnIdleAndSteerOnActive` | idle: `Steered == false`, status becomes `active`; second `turn/start`: same turn id, `Steered == true` |
| `TestLoadedListPaginates` | with 3 threads and `limit: 2`, the first page has `nextCursor` and the second has the rest |
| `TestDropStopRestart` | `DropConnections` ends the client's read with an error and a new dial works; after `Stop` a dial fails though the socket file exists; after `Restart` it works |
| `TestCleanupRemovesSocketDir` | after a subtest's cleanup, the socket directory is gone |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/codexwake/fakedaemon/ -count=1`
Expected: FAIL (package does not compile).

- [ ] **Step 3: Implement `fakedaemon.go`**

`http.Server` on `net.Listen("unix", path)`, handler `websocket.Accept(w, r, opts)` with the options Finding 1 requires, one goroutine per connection reading with `conn.Read(ctx)` and writing `websocket.MessageText` frames under a per-connection mutex. All state behind one mutex.

- [ ] **Step 4: Run tests, race, verify, commit**

Run: `go test -race ./internal/codexwake/fakedaemon/ -count=1` then `make verify`
Expected: PASS, `verify: OK`

```bash
git add internal/codexwake/fakedaemon
git commit -m "test(codexwake): fake app-server daemon harness (#77)"
```

---

### Task 3: Protocol client

**Files:**
- Create: `internal/codexwake/protocol.go`, `internal/codexwake/client.go`
- Test: `internal/codexwake/client_test.go`

**Interfaces:**
- Consumes: `fakedaemon` (Task 2); Findings 1, 2, 6.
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

func Dial(ctx context.Context, o DialOptions) (*Client, error)  // upgrade, initialize, initialized
func (c *Client) LoadedThreads(ctx context.Context) ([]string, error)       // follows nextCursor
func (c *Client) ThreadStatus(ctx context.Context) (Status, error)          // thread/read of o.ThreadID, includeTurns false
func (c *Client) StartTurn(ctx context.Context, text string) (turnID string, steered bool, err error)
func (c *Client) Changed() <-chan struct{} // capacity 1; a token for each thread/status/changed, turn/started or turn/completed naming o.ThreadID
func (c *Client) Done() <-chan struct{}    // closed when the connection has ended
func (c *Client) Close() error
```

Hand-written structs for these messages only (builder's call; the snapshot in `testdata/schema` is the reference). `clientInfo` is `{"name":"agentbus","version":o.Version}`. `StartTurn` sends `{"threadId","input":[{"type":"text","text":…}],"turnTrigger":"agentbus"}` (omit `turnTrigger` if Finding 6 says it is rejected). `steered` is true when the returned turn id equals the last `turn/started` id the client saw for the thread before it sent the request.

- [ ] **Step 1: Write the failing tests**

| Test | Asserts |
|---|---|
| `TestDialInitializes` | the fake saw `initialize` with `clientInfo.name == "agentbus"`, then `initialized`, in that order |
| `TestDialFailsWhenInitializeRefused` | `FailInitialize("nope")`: `Dial` returns an `*RPCError` containing "nope" and leaves no open connection |
| `TestDialNoListener` | after `Stop()`: `Dial` returns an error within 2 s |
| `TestLoadedThreadsFollowsCursor` | 3 threads, fake page size 2: all 3 returned |
| `TestThreadStatus` | table: `idle`, `active`, `notLoaded`, `systemError`, `weird` each come back verbatim; the request has `includeTurns` false or absent |
| `TestStartTurnParams` | exactly the keys `threadId`, `input`, `turnTrigger`; `input == [{"type":"text","text":"hello"}]`; returns the fake's turn id |
| `TestStartTurnError` | `OnTurnStart` returns `RPCError{-32000,"busy"}`: `errors.As` finds an `*RPCError` with that message |
| `TestStartTurnSteered` | thread `active` with a running turn the client was notified of: `steered == true` |
| `TestChangedCoalesces` | five `SetStatus` calls with no reader leave one token; a status change for another thread leaves none |
| `TestClientSurvivesLargeFrame` (Review Focus 3) | `Send` a 1 MiB notification, then `ThreadStatus` succeeds on the same connection |
| `TestClientIgnoresUnknownAndServerRequests` (Review Focus 3) | `Send` an unknown notification and `{"id":99,"method":"item/commandExecution/requestApproval","params":{}}`: the fake receives no frame with `id` 99, and `ThreadStatus` still succeeds |
| `TestRequestTimeoutClosesConnection` | the fake never answers `thread/read`: the call returns an error after the request timeout (test-shortened) and `Done()` closes |
| `TestCloseEndsDone` | `Close()` closes `Done()`; a later call returns an error, not a hang |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/codexwake/ -run 'TestDial|TestLoaded|TestThreadStatus|TestStartTurn|TestChanged|TestClient|TestRequestTimeout|TestClose' -count=1`
Expected: FAIL (undefined: `Dial`).

- [ ] **Step 3: Implement**

`websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: …})` with the URL and options from Finding 1 and a transport whose `DialContext` dials `"unix"`, `o.SocketPath`; `conn.SetReadLimit(16 << 20)`. One reader goroutine routes responses by id to waiting callers and turns notifications into `Changed()` tokens; writes go through one mutex (`conn.Write(ctx, websocket.MessageText, b)`). A frame with both `id` and `method` is a server request: never answer it, log its method once at warn. The request timeout is a package variable (`requestTimeout = 10 * time.Second`) the test shortens. `Close` uses `conn.CloseNow()`.

- [ ] **Step 4: Run tests, race, verify, commit**

Run: `go test -race ./internal/codexwake/ -count=1` then `make verify`
Expected: PASS, `verify: OK`

```bash
git add internal/codexwake/protocol.go internal/codexwake/client.go internal/codexwake/client_test.go
git commit -m "feat(codexwake): app-server JSON-RPC client over the control socket (#77)"
```

---

### Task 4: One source for the wake text; a park survives a wake turn

**Files:**
- Modify: `internal/cli/stophook.go` (`stopReason`, :57-97), `internal/cli/park.go` (`UnparkHook`, :62), `internal/cli/hookinput.go` (`HookInput`)
- Test: `internal/cli/stophook_test.go`, `internal/cli/park_test.go`

**Interfaces:**
- Produces (package `cli`):

```go
// WakeMatch is the wake predicate of `agentbus wait -as as` with no filter.
func WakeMatch(b *bus.Bus, as string) func(bus.Message) bool   // parkedMatch(b, as, nil)

// IdleWakePrompt is the text of the turn the Codex wake bridge starts for as,
// or "" when it must not wake now.
func IdleWakePrompt(b *bus.Bus, cfg config.Config, as string) string
```

`IdleWakePrompt` is `""` when `b.DrainSilencesStop(as)`, when `as` has no live session (`b.SessionLive`), on any error, and when no unreceived message passes `WakeMatch`. A status nudge alone is never a prompt. Otherwise it is the nudge (when `statusNudge` gives one), a space, and the head with channels: `Agentbus: N new message(s) for <as> on <channels>. Call receive (ack the previous batch) and handle what concerns you.` with no trailing space and no "background wait" tail.

`stopReason` and `IdleWakePrompt` build the head through one unexported helper; `stopReason`'s output does not change by a byte. `HookInput` gains `Prompt string` (`json:"prompt"`). `UnparkHook` returns without unparking when `hi.Prompt`, trimmed, starts with `Agentbus: ` and ends with `Call receive (ack the previous batch) and handle what concerns you.` (my call, Review Focus 1).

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
| `TestUnparkHookIgnoresWakePrompt` (Review Focus 1) | parked; `UnparkHook` with `hi.Prompt` set to an `IdleWakePrompt` result, with and without the nudge prefix: still parked. With `hi.Prompt == "fix the build"` or empty: unparked |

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

### Task 5: Config key `codex_wake`

**Files:**
- Modify: `internal/config/config.go` (`Config` :18, `Default` :84)
- Modify: `docs/install.md` (after the `upgrade_drain_minutes` paragraph, :518), `docs/configuration-proposal.md` (table, after :65)
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces: `Config.CodexWake bool` (`json:"codex_wake"`), `Default().CodexWake == true`.

- [ ] **Step 1: Write the failing test** `TestCodexWake`

Asserts: no file gives `true`; `{}` gives `true`; `{"codex_wake": false}` gives `false`; `{"codex_wake": null}`, `{"codex_wake": "no"}` and `{"codex_wake": 0}` each fail with an error naming `codex_wake`.

- [ ] **Step 2: Run to see it fail**

Run: `go test ./internal/config/ -run TestCodexWake -count=1`
Expected: FAIL (`unknown field "codex_wake"`).

- [ ] **Step 3: Add the field, with a comment, and the default**

- [ ] **Step 4: Document it**

`docs/install.md`, new paragraph: "`codex_wake` (default true) lets agentbus start a turn in an idle Codex thread when a message arrives for its agent (see [Codex idle wake](#codex-idle-wake)). `false` turns that off for every `agentbus mcp` started afterwards; running ones keep their setting until restarted." `docs/configuration-proposal.md`: a row `codex_wake | true | N/A | true / false | Start a turn in an idle Codex thread when a message arrives (macOS and Linux, Codex app-server daemon)`. Task 8 writes the section the link points to.

- [ ] **Step 5: Run, verify, commit**

Run: `go test ./internal/config/ -count=1` then `make verify`
Expected: PASS, `verify: OK`

```bash
git add internal/config/config.go internal/config/config_test.go docs/install.md docs/configuration-proposal.md
git commit -m "feat(config): codex_wake key, default true (#77)"
```

---

### Task 6: Bridge state machine

**Files:**
- Create: `internal/codexwake/bridge.go`
- Test: `internal/codexwake/bridge_test.go`

**Interfaces:**
- Consumes: `Dial`, `Client`, `Status`, `RPCError` (Task 3); `fakedaemon` (Task 2).
- Produces:

```go
type Timing struct {
	Settle, Poll, WokenPoll, WokenGrace, BackoffMin, BackoffMax time.Duration
	MaxWakes int
}
func DefaultTiming() Timing // 2s, 5s, 1s, 15s, 1s, 60s, 3

type Deps struct {
	As, ThreadID string
	Dial   func(ctx context.Context) (*Client, error)
	Wait   func(ctx context.Context) error // nil: a message as would be woken for is unreceived; blocks until then
	Prompt func() string                   // the turn text now, or "" for "do not wake now"
	Log    *slog.Logger
	Timing Timing
}
func New(d Deps) *Bridge
func (b *Bridge) Run(ctx context.Context) // returns when ctx is done, with the connection closed
func (b *Bridge) NoteReceive()            // the agent's receive succeeded: clears the loop guard
```

The algorithm (signatures and tests don't fix it, so it is stated here). Every wait below also ends on `ctx.Done()` (return) and on the client's `Done()` (go to Connect).

1. **Connect.** `Dial`. On error wait the backoff (starts at `BackoffMin`, doubles to `BackoffMax`, resets on a successful dial) and retry. Then `LoadedThreads` must contain `ThreadID`; if not, keep the connection and re-check at the same backoff.
2. **Armed.** `Wait(ctx)`. On an error other than cancellation, wait `Poll` and retry.
3. **Settle.** Wait `Settle`.
4. **Evaluate.** If the loop guard is tripped, wait for `NoteReceive`, then go to 2. `text := Prompt()`; if `""`, wait `Poll` and go to 2. Read `ThreadStatus` (this is the read immediately before `turn/start`; nothing may wait between the two):
   - `idle`: `StartTurn(text)`. On error, wait the backoff and go to 2. On success count one wake and go to 5; if `steered`, log a warning.
   - `active`, `systemError`, or any other value: no wake. Wait for a `Changed()` token or `Poll`, then repeat 4. `systemError` and unrecognized values are logged once each.
   - `notLoaded`, or an error saying the thread is unknown: go to the re-check in 1.
5. **Woken.** The idle period is spent. Read `ThreadStatus` every `WokenPoll` and on each `Changed()` token until `active` has been seen and then `idle`, or until `WokenGrace` has passed with only `idle` seen (the turn ended inside a poll gap or never ran; the loop guard bounds repeats). Then go to 2.
6. **Loop guard.** A successful `StartTurn` increments a counter; `NoteReceive` zeroes it. At `MaxWakes` the bridge logs one warning and stops firing until `NoteReceive`.

Logging: one line per state change (unreachable, connected, thread not loaded, system error, unknown status, guard tripped, guard cleared), keyed so repeats are silent.

- [ ] **Step 1: Write the failing tests**

Test timing: `Timing{Settle: 20ms, Poll: 50ms, WokenPoll: 10ms, WokenGrace: 150ms, BackoffMin: 10ms, BackoffMax: 40ms, MaxWakes: 3}`. A test double supplies `Wait` and `Prompt` from one settable pending count (`Prompt` returns `"wake N"`). "Never" means not within 10 × `Settle`; "eventually" means within 2 s. Every test also asserts no recorded `TurnStart` has `Steered == true` unless it says otherwise.

| Test | Asserts |
|---|---|
| `TestWakesOnceForIdleThread` | pending 1, thread idle: eventually exactly one `turn/start` with text `"wake 1"` and the bridge's thread id; never a second while the fake stays `active` |
| `TestSecondWakeNeedsActiveThenIdle` | after the first wake, `SetStatus(idle)` with messages still pending: eventually a second `turn/start` |
| `TestBurstGivesOneTurn` | pending goes 1, 2, 3 inside `Settle`: one `turn/start`, text `"wake 3"` |
| `TestNoFireWhileActiveThenFiresOnIdle` | thread `active`, pending 1: never; `SetStatus(idle)`: eventually one |
| `TestNoFireWhenThreadTurnsActiveDuringSettle` (Review Focus 2) | `SetStatus(active)` inside the settle window: never a `turn/start` |
| `TestNoFireWhenPromptEmptyAfterSettle` (Review Focus 2) | pending set to 0 inside the settle window: never; pending 1 again: eventually one |
| `TestSystemErrorNeverWoken` | `systemError`: never, one log record; `SetStatus(idle)`: eventually one |
| `TestUnknownStatusNeverWoken` | status `weird`: never, one log record |
| `TestPollOnlyMode` | `Notify(false)`: a thread going `active` then `idle` is still woken within 2 s |
| `TestWokenGraceRearms` | `OnTurnStart` leaves the thread `idle`: a second `turn/start` comes no sooner than `WokenGrace` after the first, and the total stops at 3 |
| `TestLoopGuardStopsAndResumes` | cycle idle/active with pending kept at 1 and no `NoteReceive`: exactly 3 `turn/start`, one warning; `NoteReceive()`: a fourth follows the next idle |
| `TestThreadNotLoadedBacksOffAndRecovers` | thread absent: never, `Connections() == 1`, one log record; `AddThread(idle)`: eventually one `turn/start` |
| `TestReconnectAfterDrop` | `DropConnections()`: `Connections()` reaches 2 and a later message still wakes |
| `TestDaemonDownBacksOffQuietly` (Review Focus 4) | `Stop()` before `Run` (dead socket file): over 300 ms at most 12 dial attempts (count them in the `Dial` dep) and exactly one "unreachable" log record; `Restart()`: eventually connected and waking |
| `TestInitializeFailureBacksOffQuietly` (Review Focus 4) | `FailInitialize("unsupported")`: same bounds; clearing it recovers |
| `TestTurnStartErrorBacksOff` (Review Focus 4) | `OnTurnStart` returns an `RPCError` twice, then succeeds: errors don't count toward the loop guard, attempts are at least `BackoffMin` apart, and one wake is recorded in the end |
| `TestSteeredTurnLogsWarning` | `OnTurnStart` returns the id of a turn already announced by `turn/started`: one warning record |
| `TestRunStopsOnCancel` | cancel while armed, settling, woken and disconnected: `Run` returns within 1 s each time and the fake sees the connection close |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/codexwake/ -run 'TestWakes|TestSecondWake|TestBurst|TestNoFire|TestSystemError|TestUnknownStatus|TestPollOnly|TestWokenGrace|TestLoopGuard|TestThreadNotLoaded|TestReconnect|TestDaemonDown|TestInitializeFailure|TestTurnStartError|TestSteered|TestRunStops' -count=1`
Expected: FAIL (undefined: `New`).

- [ ] **Step 3: Implement `bridge.go` as the algorithm above**

One goroutine; no shared state except the guard counter and the `NoteReceive` signal (a capacity-1 channel plus an atomic counter).

- [ ] **Step 4: Run tests 20 times under race, verify, commit**

Run: `go test -race ./internal/codexwake/ -count=20` then `make verify`
Expected: PASS every run, `verify: OK`

```bash
git add internal/codexwake/bridge.go internal/codexwake/bridge_test.go
git commit -m "feat(codexwake): wake bridge state machine (#77)"
```

---

### Task 7: Activation and wiring into `agentbus mcp`

**Files:**
- Create: `internal/codexwake/socket.go`, `internal/codexwake/socket_test.go`
- Create: `internal/mcpserver/wake.go`, `internal/mcpserver/wake_test.go`
- Modify: `internal/mcpserver/server.go` (`newServer` :400, register handler after `applyPersistent` :540, receive handler :646, `Run` :742-791)

**Interfaces:**
- Consumes: `codexwake.New`, `Deps`, `DefaultTiming`, `Dial` (Tasks 3, 6); `cli.WakeMatch`, `cli.IdleWakePrompt` (Task 4); `cfg.CodexWake` (Task 5).
- Produces:

```go
// package codexwake
// SocketPath is the daemon's control socket: $CODEX_HOME (else ~/.codex)
// /app-server-control/app-server-control.sock when that is a socket; otherwise
// socketPath from `codex app-server daemon version`, run at most once per
// process with a 5 s timeout. An error means no socket.
func SocketPath(ctx context.Context) (string, error)

// package mcpserver
type wakeManager struct{ /* at most one bridge */ }
func newWakeManager(ctx context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger) *wakeManager
func newServer(exit context.Context, b *bus.Bus, cfg config.Config, log *slog.Logger, wake *wakeManager) *mcp.Server // was four parameters
func (m *wakeManager) registered(name, parent, sessionKey, client string) // never blocks
func (m *wakeManager) received(as string)
func (m *wakeManager) stop() // cancels the bridge and waits for it

// wakeOff is why the bridge is off for this register, or "".
func wakeOff(cfg config.Config, goos, client, name, parent, sessionKey string) string
```

`wakeOff` reasons, in this order, exact strings: `codex_wake is false`, `not supported on windows`, `client is not Codex` (client `!= "codex-mcp-client"`), `subagent identity` (`parent != ""` or `/` in the name), `no session key`. The socket check runs in the bridge goroutine, because the lookup may run a command: reason `no daemon socket`. Each off decision logs one info line `codex wake off` with `as` and `reason`.

`registered` rules: a register with `parent != ""` changes nothing. The same `(name, sessionKey)` as the running bridge changes nothing. Anything else stops the running bridge, then starts a new one if `wakeOff` is `""`. The bridge's deps:

- `Wait`: `b.Wait(ctx, as, nil, false, cli.WakeMatch(b, as), 0)`, mapping "returned messages" to `nil`.
- `Prompt`: `""` unless `b.Owns(as)`; else `cli.IdleWakePrompt(b, cfg, as)`. `Owns` keeps a second `agentbus mcp` that briefly shares the thread (a restart overlap) from firing too.
- `Dial`: `codexwake.Dial(ctx, DialOptions{SocketPath, Version, ThreadID: sessionKey})`.

`server.go`: `newServer` takes the manager (nil in `NewServer`, so the TUI and existing tests are unaffected; nil methods are no-ops). The register handler calls `registered(reg.Sender, in.Parent, in.SessionKey, clientName)` after `applyPersistent`. The receive handler calls `received(in.As)` only when `ReceiveContext` returned no error (my call: a failed `receive` must not clear the loop guard); `received` clears the guard only when `as` is the running bridge's identity. `Run` creates the manager with its `ctx` and defers `stop()` after the `b.Close` defer, so the bridge is gone before the bus closes.

State (second run, overlap, leftovers): the bridge writes nothing to disk and nothing to the database, so a restarted process starts clean; an overlapping process is held off by `Owns`; a crash leaves only a closed socket connection.

- [ ] **Step 1: Write the failing tests**

Seams in `wake.go`: `wakeGOOS = runtime.GOOS`, `wakeSocketPath = codexwake.SocketPath`, `wakeTiming = codexwake.DefaultTiming`. Tests set short timing, point `wakeSocketPath` at a `fakedaemon`, connect with `mcp.NewClient(&mcp.Implementation{Name: "codex-mcp-client", Version: "0.177.3"}, nil)` over in-memory transports (as `server_test.go:1222-1238` does, but building the server with `newServer(ctx, b, cfg, log, mgr)` and a manager from `newWakeManager`, because `NewServer` passes a nil manager), register with `session_key` equal to a thread the fake has loaded and idle, and set `StatusStaleMinutes` to 0 unless the test is about the nudge.

| Test | Asserts |
|---|---|
| `TestSocketPath` (`socket_test.go`; skips on Windows; `CODEX_HOME` is a directory from `os.MkdirTemp("/tmp", "abw")`, because the fixed suffix is 43 bytes of the 104-byte socket path limit) | `CODEX_HOME` pointing at a dir with a listening socket at the fixed relative path: that path; a regular file there and no `codex` on `PATH`: an error; the fallback command runs at most once across two calls (seam for the command runner) |
| `TestWakeOffReasons` | table over `wakeOff`: each input gives its exact reason; the all-good input gives `""` |
| `TestWakeOffMakesNoConnection` | for `codex_wake` false, client `claude-code`, a subagent register, a keyless register, `wakeGOOS = "windows"`, and a missing socket: a DM arrives, the fake's `Connections()` stays 0 and it records no `turn/start`; the log has exactly one `codex wake off` record, with that case's reason |
| `TestWakeFiresForDM` | another identity sends a DM: eventually one `turn/start`, text `== "Agentbus: 1 new message(s) for <as> on dm/<as>. Call receive (ack the previous batch) and handle what concerns you."`, `Trigger == "agentbus"`; the receiver's cursor and pending batch are unchanged (a following `receive` returns the DM) |
| `TestWakeOwnMessagesNeverFire` | the identity sends to its own subscribed channel: never |
| `TestWakeParkedOnlyDMs` | parked: a channel message never fires; a DM fires once; still parked afterwards |
| `TestWakeDrainSilences` | drain started and the identity replied ready (set up as `TestStopHookDuringDrain`, `internal/cli/stophook_test.go:316`, does): a DM never fires |
| `TestWakeReceiveClearsLoopGuard` | three wakes with no `receive` stop the bridge; a failed `receive` (bad ack token) does not resume it; a successful `receive` as another identity of the process (a subagent) does not; a successful `receive` as the bridge's identity does |
| `TestWakeReregisterKeepsOneBridge` | the same register twice: `Connections() == 1` |
| `TestWakeRenameRestartsBridge` | `rename=true` to a new name: the first connection closes, and a DM to the new name fires with the new name in the text; a DM to the old name never fires |
| `TestWakeNewSessionKeyRebinds` (Review Focus 5) | `m.registered("Sam", "", key2, codex)` after `key1`: the `key1` bridge's connection closes; a wake goes to thread `key2`, never `key1` |
| `TestWakeKeylessReregisterStops` (Review Focus 5) | a keyless register of the same name: the connection closes, a DM never fires, one `no session key` record |
| `TestWakeRegisterDoesNotBlock` | `wakeSocketPath` blocks for 1 s: the `register` call returns in under 300 ms |
| `TestWakeStopWaits` | `m.stop()` returns only after the bridge goroutine ended (the fake saw the close); a later bus close is clean under `-race` |

- [ ] **Step 2: Run to see them fail**

Run: `go test ./internal/mcpserver/ -run Wake -count=1 && go test ./internal/codexwake/ -run TestSocketPath -count=1`
Expected: FAIL (undefined: `newWakeManager`, `SocketPath`).

- [ ] **Step 3: Implement `socket.go`, `wake.go` and the three `server.go` call sites**

- [ ] **Step 4: Run tests, race, the whole gate, commit**

Run: `go test -race ./internal/mcpserver/ -run Wake -count=5 && go test -race ./internal/codexwake/ -count=1` then `make verify` (its `vet-cross` step proves the Windows build compiles with the bridge present and off)
Expected: PASS, `verify: OK`

```bash
git add internal/codexwake/socket.go internal/codexwake/socket_test.go internal/mcpserver/wake.go internal/mcpserver/wake_test.go internal/mcpserver/server.go
git commit -m "feat(mcp): start the Codex wake bridge after register (#77)"
```

---

### Task 8: ADR 0038, protocol text, skill, docs, live check

**Files:**
- Create: `docs/adr/0038-codex-wake-bridge.md`
- Modify: `docs/adr/0012-stop-hook-and-idle-wake.md` (append an amendment; change nothing above it)
- Modify: `internal/cli/identity.go` (`protocol`, :365-367), `internal/cli/stophook.go` (comment at :91), `internal/cli/skills/using-agentbus/SKILL.md` (:329-333, :388)
- Modify: `internal/cli/testdata/install_golden/*` (regenerated), `internal/cli/cli_test.go` (protocol pin, near :130)
- Modify: `docs/install.md` (:658-660, :896, new section "Codex idle wake", live check after :785), `README.md` (:108-109)
- Modify: `docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md` (status line only)

**Interfaces:**
- Consumes: the findings note (Task 1), the values as built (Tasks 3 to 7).

- [ ] **Step 1: Pin the new protocol sentence first**

In `internal/cli/cli_test.go` (`TestIdentityLineIsPrescriptive`, :124), add to the protocol's expected lines: `On Codex, never run a background wait: when Codex runs its app-server` (the first line of the new sentence).

Run: `go test ./internal/cli/ -run TestIdentityLineIsPrescriptive -count=1`
Expected: FAIL (the text is not there yet).

- [ ] **Step 2: Change the agent-facing text** (exact copy)

`identity.go`, replace `Codex has no idle wake: rely on receive at the end of each task.` with:

> On Codex, never run a background wait: when Codex runs its app-server daemon (macOS and Linux), agentbus starts a turn for you when a message arrives while you are idle, and that turn tells you to call receive; otherwise Codex has no idle wake, so rely on receive at the end of each task.

The `Except on Codex, keep a background "agentbus wait …"` line and the Stop hook tail stay as they are. `stophook.go:91` comment becomes: `// ADR 0025: one tail for every harness. Codex runs no background wait; its idle wake is the app-server bridge (ADR 0038).`

`SKILL.md` :329-333, replace the paragraph's last sentence (`Codex has no idle wake … the Stop hook.`) with:

> On Codex, skip it: Codex reads background shells only when the model asks. When Codex runs its app-server daemon (macOS and Linux), agentbus starts a turn in your idle thread when a message arrives. The turn's prompt begins with "Agentbus:" and tells you to call `receive`: do that, handle what concerns you, and stop. After three such turns with no `receive` in between, agentbus stops waking you until you call it. Without the daemon, or on Windows, Codex has no idle wake: rely on `receive` after each task and the Stop hook.

`SKILL.md` :388 keeps "(except on Codex)".

- [ ] **Step 3: Regenerate the golden files and read the diff**

Run: `go test ./internal/cli/ -run Golden -update-golden -count=1 && git --no-pager diff --stat internal/cli/testdata`
Expected: only skill and protocol text hashes or bodies change. Then `go test ./internal/cli/ -count=1` passes.

- [ ] **Step 4: Write ADR 0038** in the form of ADR 0037

- Status: Accepted (approved by Eric 2026-12-12). Issue #77. Amends ADR 0012 ("Codex has no idle wake") for Codex with the app-server daemon.
- Context: three sentences from the spec's Intent, and links to the spec, this plan and the findings note.
- **Human decisions (Eric, 2026-12-12)**, labeled as such: (1) on by default, with an off switch (`codex_wake` and parking); this replaces the "Opt-in" acceptance criterion in issue #77's text. (2) The bridge runs inside each Codex thread's own `agentbus mcp` process. (3) Spike both `turn/start` and `codex queue`, and prefer `codex queue` if it passes; this plan runs only because it did not, so the ADR says which criterion failed, citing Findings 10 to 12.
- **Implementation rulings (not human decisions)**: the spec's "My call" items (idle re-check before `turn/start`, loop guard, back off on `notLoaded`, spike first) and this plan's: values as built (settle, poll, grace, backoff, guard count); a successful `receive` is what clears the guard; a wake turn does not lift a park; `thread/read` polling is the status source and notifications only shorten the wait; the bridge never answers a server request; socket path lookup order; hand-written protocol structs with a schema snapshot; a peer's automatic reply gets no mechanism of its own (the per-agent loop guard and ordinary message semantics, as on the other harnesses).
- Consequences: one daemon connection per Codex thread; nothing on Windows or without the daemon; a custom `CODEX_HOME` that the MCP server's environment doesn't carry leaves the bridge off unless `codex` is on `PATH`; the wake appears in the transcript as a user message; the millisecond race with a human prompt is accepted.

- [ ] **Step 5: Amend ADR 0012**

Append `## Amendment (2026-12-12)`: Codex gets an idle wake through its app-server daemon (ADR 0038, #77) on macOS and Linux; "Codex has no idle wake" still holds on Windows and without the daemon; Codex still runs no background `wait`; the Stop hook is unchanged. Text above stays as written.

- [ ] **Step 6: Update install.md and the README**

- `docs/install.md` :658-660: replace the paragraph with two sentences pointing at the new section.
- New section `## Codex idle wake` (the anchor Task 5 links to): what it does; when it is active (the five conditions from the spec, including macOS and Linux only); the off switch (`codex_wake: false`, and `agentbus park` for everything but DMs); what the turn looks like (the fixed text); limits (loop guard at 3, no wake when the thread is active or in `systemError`, a custom `CODEX_HOME`); where it logs (the agentbus log, `codex wake` lines).
- :896: `Codex has no idle wake.` becomes `Codex runs neither; see [Codex idle wake](#codex-idle-wake).`
- Live check, after the "Live verification" block at :785: "**Live verification: Codex idle wake.** Start Codex in a repository and let the agent register. Wait until it is idle. From another agent, or `agentbus send`, send it a DM. Within about 10 seconds Codex takes one turn that begins with `Agentbus: 1 new message(s)` and calls `receive`. It takes no second turn. Repeat with `codex_wake: false` and a restarted Codex: no turn starts."
- `README.md` :108-109: "**Codex** doesn't wake an idle session when a background command finishes, so agentbus starts the turn itself through Codex's app-server daemon (macOS and Linux)." Leave the screenshots and their captions alone.
- Every claim written here is checked against the code or the findings note, not memory. No hostnames, user names, thread ids or paths under a home directory.

- [ ] **Step 7: Mark the spec approved**

Spec line 3: `Status: draft for Eric's approval.` becomes `Status: approved by Eric 2026-12-12 (ADR 0038).`

- [ ] **Step 8: Verify and commit**

Run: `make verify`
Expected: `verify: OK`

```bash
git add docs/adr/0038-codex-wake-bridge.md docs/adr/0012-stop-hook-and-idle-wake.md internal/cli/identity.go internal/cli/stophook.go internal/cli/skills/using-agentbus/SKILL.md internal/cli/testdata/install_golden internal/cli/cli_test.go docs/install.md README.md docs/superpowers/specs/2026-12-12-codex-wake-bridge-design.md
git commit -m "docs: Codex wake bridge in ADR 0038, the protocol text, the skill and install.md (#77)"
```

- [ ] **Step 9: MANUAL STEP FOR ERIC: the live check**

Build (`make build`) and tell Eric the bridge is ready for the live check in `docs/install.md` ("Live verification: Codex idle wake"), with the `make verify` result and the Task 6 and Task 7 race-run results. The installed binary must be the new build and Codex must be restarted to load it. Do not push or release; report the result of his check and stop.
