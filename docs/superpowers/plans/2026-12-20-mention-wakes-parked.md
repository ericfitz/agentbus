# @mentions wake parked agents: implementation plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A parked agent wakes for a DM or for an `@<name>` mention of it in a chat-channel message it is subscribed to.

**Architecture:** One pure function decides "m mentions as". `parkedMatch` (the single parked wake predicate behind wait, watch, the Stop hook and the Codex wake) accepts a mention as well as a DM. The Stop hook's parked peek widens from the inbox to all subscriptions without letting a backlog hide a mention. Protocol and skill text follow.

**Tech Stack:** Go; tests with `go test`; done gate `make verify`.

**Spec:** `docs/superpowers/specs/2026-12-20-mention-wakes-parked-design.md` (ADR 0040).

## Global Constraints

- Unparked behavior must not change.
- Mentions never apply to `dm/…`, `tasks/…`, `memory` or `memory/…` channels.
- Subject is not scanned; content only. Match is exact and case-sensitive.
- No schema change, no new `send` parameter.
- Done gate: `make verify`.

## Review Focus

- A name that is a prefix of another (`@agentmesh` vs `@agentmesh-codex`) must not wake the shorter name's agent. Pinned in Task 1 table test.
- An email-like `x@Pat` must not mention Pat. Pinned in Task 1.
- A mention behind more than `receive_max_count` non-matching channel messages must still block the parked Stop hook. Pinned in Task 1 (Step 5 and Step 6).
- A mention on a channel the agent is not subscribed to must not wake it. Pinned in Task 1.
- Names containing spaces or dots (`NameRule` allows them): `@my agent` matches when followed by a boundary. Pinned in Task 1 table test.

---

### Task 1: mention predicate and parked wake

**Files:**
- Modify: `internal/cli/park.go` (new unexported `mentions`, `parkedMatch`), `internal/cli/wait.go` (`waitMatch`), `internal/cli/stophook.go` (parked branch), `internal/bus/wait.go` (`Wait` retry).
- Test: `internal/cli/park_test.go`, `internal/bus/wait_test.go`.

**Interfaces:**
- Produces: `func mentions(m bus.Message, as string) bool` in `internal/cli/park.go`. False when `m.Channel` starts with `dm/`, `tasks/` or `memory/`, or equals `tasks` or `memory`. (Unprefixed memory-kind channels are unreachable: agents cannot subscribe to memory channels, ADR 0025 decision 7.) Otherwise true when `m.Content` contains `@`+as satisfying the spec's boundary rule. Messages delivered through a tag subscription count as subscribed (ruling, see ledger).

- [ ] **Step 1: Table test `TestMentions`** in `internal/cli/park_test.go`, channel `dev` unless stated, as=`Pat` unless stated:
  - `"hey @Pat"` → true; `"@Pat"` → true; `"@Pat, please"` → true; `"(@Pat)"` → true; `"ask @Pat."` → true
  - `"hey @Patrick"` → false; `"@Pat-2"` → false; `"@Pat_x"` → false; `"@Pat.io"` → false
  - `"x@Pat"` → false; `"hey @pat"` → false (case)
  - as=`agentmesh`: `"@agentmesh-codex"` → false; `"@agentmesh-codex and @agentmesh"` → true
  - as=`my agent`: `"cc @my agent now"` → true
  - channel `dm/Pat`, `tasks/x`, `tasks`, `memory`, `memory/agentbus` with `"@Pat"` → false
- [ ] **Step 2:** `go test ./internal/cli -run TestMentions` fails (undefined).
- [ ] **Step 3:** Implement `mentions`: scan every occurrence of `"@"+as` (not just the first), apply the before/after rune rules with `unicode.IsLetter`/`unicode.IsDigit` on decoded runes.
- [ ] **Step 4:** Test passes.
- [ ] **Step 5: `bus.Wait` looks past rejected messages.** Test `TestWaitLooksPastRejectedBacklog` in `internal/bus/wait_test.go`: with `ReceiveMaxCount` 3, five channel messages a match rejects then one it accepts; `Wait` with `time.Nanosecond` timeout returns the accepted one. Fails today (returns nil after one peek). Fix: in `Wait`, when `out` is empty and `msgs` is non-empty, `continue` at once (the same retry `WaitAbove` has), before the deadline check.
- [ ] **Step 6: park tests** in `internal/cli/park_test.go`:
  - Rewrite `TestParkedWaitWithFilterStillRequiresDM` as `TestParkedWaitWakesOnMention`: parked Pat, Sam sends `"chatter"` to `dev` → wait (300 ms) times out; Sam sends `"hey @Pat"` to `dev` → wait wakes and prints the `dev` message. Then, with `Filter: "nomatch"`, another mention still wakes (waitMatch bypass).
  - `TestParkedWaitIgnoresMentionOnUnsubscribedChannel`: Sam creates `other` (Pat not subscribed), sends `"@Pat"` → parked wait times out.
  - Rewrite `TestStopHookParkedKeepsOnlyDMs` as `TestStopHookParkedKeepsDMsAndMentions`: `cfg.ReceiveMaxCount = 3`; unparked, a channel message blocks (as today); parked, 5 `"chatter"` on dev → no block; one mention `"@"+me` on dev → block naming `dev`; a DM → block naming the inbox.
- [ ] **Step 7:** Run `go test ./internal/cli -run 'Park|StopHook|Mentions'`; new tests fail.
- [ ] **Step 8:** `parkedMatch`: while parked accept `m.Channel == inbox || mentions(m, as)`. `waitMatch`: add `|| mentions(m, as)` to its bypass. Stop hook parked branch (stophook.go ~181-186): delete the `only` inbox restriction and its comments; `Wait`'s retry from Step 5 keeps a backlog from hiding a mention. Update comments that say "only DMs".
- [ ] **Step 9:** `go test ./internal/cli ./internal/bus ./internal/mcpserver` passes (the Codex wake uses `cli.WakeMatch`; existing `internal/mcpserver/wake_test.go` parked tests must still pass).
- [ ] **Step 10:** Commit `feat: @mentions wake parked agents (ADR 0040)`.

### Task 2: protocol and skill text

**Files:**
- Modify: `internal/cli/identity.go` (line with "a parked one wakes only for DMs"), `internal/cli/cli_test.go` (matching expected fragment), `internal/cli/skills/using-agentbus/SKILL.md` (`### Park` and `## Direct messages`), install golden files.

- [ ] **Step 1:** Protocol: "a parked one wakes only for DMs" → "a parked one wakes only for DMs and for @<name> mentions on its subscribed channels". Update the cli_test fragment to match.
- [ ] **Step 2:** Skill `### Park`: "only for direct messages" → "only for direct messages and for `@<your name>` mentions in messages on channels you subscribe to". Skill `## Direct messages`: add one sentence: "To ask a specific agent to act on something the channel should see, post once on the channel and mention `@<name>`; do not also DM it or post a pointer to the DM. A mention wakes the agent even while it is parked, but only on a channel it subscribes to."
- [ ] **Step 3:** `go test ./internal/cli -run TestInstallGolden -update-golden`, then `git diff --stat` shows only hash changes for prompt/skill files.
- [ ] **Step 4:** `make verify` prints `verify: OK`.
- [ ] **Step 5:** Commit `docs: protocol and skill text for @mention wakes`.
