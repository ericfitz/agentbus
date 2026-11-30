## Memory hygiene

- A restored memory gets a full expiry period: a TUI restore now refreshes the memory's last-access time, so it is no longer deleted by the next maintenance tick when it was close to `memory_expiry_hours`.
- `memory_feedback`, the TUI restore and the TUI clear-flag now run the inspection hook (operations `memory_feedback`, `restore_memory`, `clear_memory_incorrect`); a denial leaves the memory unchanged. A rejected feedback verdict is echoed at most 64 characters.
- A `send` whose `reply_to` names a pruned memory is now refused with `not_found`, like a missing seq; restoring the memory makes it a valid target again.
- MCP `list_channels` no longer counts pruned memories in a channel's message count; the TUI header, `agentbus status` and the channel-delete prompt still do.

## Search

- Search orders memories flagged INCORRECT last before its 1000-row cut in every mode (text, tags-only and semantic), so flagged memories no longer push unflagged ones out of the results. The `chat` kind now also excludes task channels explicitly.

## TUI

- `R` (restore) and `f` (clear the incorrect flag) now ask for a `y` confirmation before acting, like `x` (delete). On a memory that is not pruned or not flagged, the TUI shows the error at once without a prompt, and a denial by the inspection hook shows as a toast.

## Upgrading

- Restart every harness session and the TUI after upgrading. A pre-1.22.0 binary that is still running writes memory rows without a grace period, which the maintenance tick now repairs, and it still serves pruned memories until it is restarted.
