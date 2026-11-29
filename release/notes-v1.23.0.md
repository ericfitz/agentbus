## Memory hygiene

- A restored memory gets a full expiry period: a TUI restore now refreshes the memory's last-access time, so it is no longer deleted by the next maintenance tick when it was close to `memory_expiry_hours`.

## Upgrading

- Restart every harness session and the TUI after upgrading. A pre-1.22.0 binary that is still running writes memory rows without a grace period, which the maintenance tick now repairs, and it still serves pruned memories until it is restarted.
