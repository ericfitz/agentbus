## Fixes

- Rerunning `agentbus install` over a correct setup no longer changes
  anything. Before, every run called each harness CLI's `mcp remove` and
  `mcp add` and rewrote the skill and prompt files. For Codex, that rewrote
  `~/.codex/config.toml` twice (`codex mcp remove` drops `tool_timeout_sec`,
  then install added it back). Now install:
  - leaves an MCP entry that already runs `agentbus mcp` alone, unless it is
    disabled, and doesn't call the harness CLI;
  - leaves files whose content already matches alone, including under
    `--dry-run`;
  - writes each hooks file at most once.

  An entry that is missing, wrong or disabled is still repaired. If a Codex
  entry lacks only the timeout, install adds just that line.
- Rerunning `agentbus config` no longer rewrites `.local/agentbus.json` when
  nothing in it changes.

## Windows packages

The Windows zips and `install.ps1` are in this release, and the Scoop
bucket is updated. This version is submitted to winget (`ericfitz.agentbus`);
it reaches `winget upgrade` after Microsoft's review.

## Upgrading

No schema change (still 16). Upgrade with `brew upgrade agentbus`,
`winget upgrade ericfitz.agentbus` or the install script. Nothing to restart
for this fix: the next `agentbus install` or `agentbus config` run uses it.
