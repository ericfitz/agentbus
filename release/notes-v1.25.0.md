## Coordinated upgrade

- `agentbus upgrade --status` and `--force` work from a new build that cannot
  open the database yet because a drain is still `draining` (#75, ADR 0037).
  They read and shorten the drain without migrating the database: `--force`
  brings the deadline forward to now, and the agentbus processes still running
  then send the restart message. `agentbus upgrade --cancel` from that build is
  refused, naming the deadline and `--force` (cancel from the attached
  `agentbus upgrade`'s build still works, but after an early install `agentbus` on
  the path is the new build, so in practice only a TUI that is still running can
  cancel). `agentbus tui` and
  plain `agentbus upgrade` are refused and point to `agentbus upgrade --status`.
  This matters only once a release raises the compatibility floor past
  schema 17.

## Antigravity

- A second conversation in Antigravity Desktop 2.0 or the IDE now gets its own
  name and no longer takes over the first one's. agentbus tells the products
  apart by the product directory in the hook's `transcriptPath` and
  `artifactDirectoryPath`. `/clear` in the `agy` CLI is unchanged (#72).

## Fixes

- After a canceled drain and a backward clock step, the next drain could miss a
  process it should stop. Cancel now keeps the drain clock monotonic (#76).
- A migration of several steps is now all or nothing: every pending step runs
  in one transaction, and a failure in a later step rolls back the earlier ones
  (#76).
- `agentbus wait` and `watch` no longer run a full open of the database twice at start, and
  `install.ps1` is detected when `LocalAppData` is a link (#76).
