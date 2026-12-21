## Upgrade

Install the new binary first (run `agentbus upgrade`, which coordinates the
agent drain and prints the install command for you to run), then run
`agentbus install` once. Install writes `tags` and
`tag_enforcement` into `~/.config/agentbus/config.json` when they are
absent, and a pre-1.28 binary refuses a config that holds either key, so
running the new install before the binary breaks every old hook, `agentbus
wait` and MCP server on the machine. To roll back, delete the two keys.
`agentbus install` also adds the Notification hook to Claude Code's
settings.json.

Restart every agent session after upgrading. A 1.27.0 MCP server that is
still running never stamps `last_call`, enforces nothing new (subject,
`result` and tags), and drops a task's `result` when it rewrites the task
document.

The database moves to schema 19, an additive column on `sessions`. The
compatibility floor stays 18, so a 1.27.0 process keeps running against it.

An idempotency key on a send with no subject now fingerprints differently
than under 1.27.0, so a retry of such a send that spans the upgrade is stored
as a new message instead of replayed.

## Changes

- `task_create` takes `claim: true` to create the task already claimed and
  `in_progress`; it fails if the task has open blockers (#109).
- Completing a task through `task_update` requires a one-line `result`
  (1-200 characters). A reopened task loses its `result`. `task_get` and
  `task_list` show it (#109).
- The MCP `send` tool requires a subject; empty, whitespace-only and
  zero-width subjects fail with `subject is required`. This amends ADR 0010
  (#109).
- The config gains `tags` (the allowed tag list, pre-filled by `agentbus
  install`) and `tag_enforcement` (`warn`, the default, or `reject`). A send
  with a tag outside the list plus the repo's own tags returns
  `unknown_tags` with a suggestion, or fails in `reject` mode. `register`
  returns `allowed_tags` (#109).
- Every MCP tool call stamps `last_call` on the identity, shown by `discover`,
  `register`'s `others` and the agentbus TUI health pane, at 30-second
  granularity (#109).
- Claude Code only: a Notification hook (`agentbus notify-hook`) sets a
  `needs-human` status while an agent waits on a permission prompt or input
  dialog. The agent's next tool call, the end of its turn, or the user's next
  prompt restores the prior status (#109).
- `agentbus install` updates the matcher of a hook it already installed, so a
  later matcher change reaches existing installs, and a config file it
  creates is mode 0600 (#111).
- Fixed a flaky `TestSendRawFrame` that sent before the connection had
  registered (#110).
