# Windows manual checks

Run the general checks in the Windows 11 ARM VM (VMware Fusion) and the
WSL2 shared-database section in a UTM guest with nested virtualization,
before the first Windows release and after any change to harness detection (`internal/procs`,
`internal/cli/stophook.go`, `internal/cli/wait.go`). The automated part is
`powershell -ExecutionPolicy Bypass -File release\test-windows.ps1` from a
checkout (needs Go and Git for Windows on PATH: `winget install --id
GoLang.Go -e` and `winget install --id Git.Git -e`); the rest is by hand.

## Harness integration

Passed 2026-10-20 (Eric, Windows 11 ARM VM).

- [x] `agentbus install` writes the Claude Code, Codex and Grok
      configuration under `%USERPROFILE%` (`.claude\settings.json`,
      `.codex\hooks.json`, `.grok\hooks\agentbus.json`) and each harness
      registers on the bus (visible in `agentbus status`).
- [x] Claude Code's Stop hook fires through Git Bash and reports the right
      identity: with two sessions in one repository the second one's hook
      wakes only for the second session's messages (`claude.exe` ->
      `bash.exe` -> `agentbus.exe` ancestry).
- [x] A background `agentbus wait` follows the harness: closing the harness
      ends the wait with exit code 4; starting a newer wait for the same
      identity ends the older one with exit code 3.
- [x] The TUI renders and accepts input in Windows Terminal (`agentbus tui`,
      keys `?`, `h`, `o`, `esc`); `o` opens the config in Notepad when
      neither `VISUAL` nor `EDITOR` is set.
- [x] `install.ps1` from the published URL installs, and upgrades while an
      MCP server is running (the old `agentbus.exe` is renamed `.old-*`
      and removed by the next run).
- [x] A background `agentbus wait` (no `-filter`) in Claude Code prints a
      wake line for a message sent to the session, a newer `wait` for the
      identity ends the older one with exit code 3, and closing the harness
      ends it.

  Passed 2026-11-30 (Windows 11 ARM VM, 1.23.1, Claude Code 2.1.332, two
  Windows Terminal tabs in `C:\Users\micro\wa` and `\wb`, sessions `wa` and
  `wb`). Step 2: B's DM (seq 6) ended A's wait with exit 0 and the JSON line
  `{"seq":6,"channel":"dm/Wa","sender":"wb","context":"wb","created_at":...,"content":""}`.
  Step 3: a second `wait -as Wa` ended the first with exit 3 and no stdout.
  Step 4: after closing A's tab with a wait running, `agentbus status` showed
  `sessions (1):` (wb only) and the only `agentbus.exe` was `agentbus mcp`;
  the exit code 4 itself was not observed, since the task runner died with
  the tab. Step 1's `sessions (2)` listing was not captured (the sessions
  register only when the model is told to; the hook only asks).

  Setup: two Claude Code sessions, A and B, started in two different
  repository folders (each registers from its SessionStart hook). Then:

  1. In A: `agentbus status` lists both sessions under `sessions (2):`
     (`<name> (<context>) since <time>`). Ask A to run `agentbus wait` as a
     background command (no flags) and to report when it ends.
  2. In B: send a message to A's inbox with the `send` tool, channel
     `dm/<A's name>`. A's wait ends with exit code 0 and prints one JSON
     line (`{"seq":...,"channel":"dm/<A's name>","sender":"<B's name>",...}`).
     A direct message's `content` and `subject` are blank in that line by
     design; a message to a subscribed shared channel prints them. A calls
     `receive` to read it.
  3. Ask A to start `agentbus wait` in the background, then a second
     `agentbus wait` in the background. The first ends with exit code 3 and
     prints nothing.
  4. Close A (`/exit`, or close its window with a wait still running).
     From B, check the wait is gone:

     ```powershell
     Get-Process agentbus -ErrorAction SilentlyContinue | Select-Object Id, StartTime
     ```

     Only B's MCP server (`agentbus mcp`) and B's waits may remain. A's
     wait ended with exit code 4 and printed nothing. Exit codes, from
     `main.go`: 0 woke, 1 `-timeout` elapsed, 2 error, 3 replaced, 4
     harness gone.
- [x] `agentbus unpark` runs as the Claude Code UserPromptSubmit hook that
      `agentbus install` installs: on each prompt it reads the hook JSON from
      stdin, prints nothing, exits 0, and ends a park left by `agentbus park`.

  Passed 2026-11-30 (Windows 11 ARM VM, 1.23.1), by the replay: `park`,
  then `'{"cwd":"C:\\Users\\micro"}' | agentbus unpark` exits 0 with no
  output and the park file is gone; `settings.json` holds exactly one
  `agentbus unpark` hook. The live-prompt half passed the same day: session
  `wa` ran `agentbus park` (`parked wa: only direct messages wake it until it
  is unparked`), the park directory held one file (`o5qq`), and after an
  ordinary prompt in `wa` it held none.

  ```powershell
  Select-String -Path "$env:USERPROFILE\.claude\settings.json" -Pattern 'agentbus unpark'   # one UserPromptSubmit match
  $park = Join-Path $env:LOCALAPPDATA 'agentbus\park'    # default data directory; `agentbus status` "data:" shows the real one
  ```

  In session A (registered): run `agentbus park` (prints `parked <A's
  name>: only direct messages and @mentions wake it until it is
  unparked`, exit 0).
  `Get-ChildItem $park` shows one file, named by the lowercase base32 of
  A's name. Submit any prompt in A: `Get-ChildItem $park` now shows no file
  (the hook ran). Replay the hook by hand from a PowerShell started in A's
  folder (park A first, since the check is that the park file disappears;
  the JSON must be valid, so backslashes are doubled):
  `'{"cwd":"C:\\path\\to\\A"}' | agentbus unpark; "exit $LASTEXITCODE"`
  prints only `exit 0`, then `Get-ChildItem $park` shows no file (use A's
  real folder in place of `C:\path\to\A`; with another path no session
  matches and the park file stays). A terminal stdin is never read, so a bare
  `agentbus unpark` typed by hand returns at once.
- [x] `agentbus park` and `agentbus unpark` without `-as`, run from the
      session's own terminal, resolve that session (`agentbus status` and
      `agentbus identity` agree) and park and unpark it; `park -as <unregistered
      name>` exits 2.

  "The session's own terminal" means a command run by the session itself
  (ask Claude Code to run it, or type `! agentbus park` at its prompt), so
  the harness ancestry matches. In A:

  ```powershell
  agentbus identity          # contains: the name parameter set to "<name>"
  agentbus status            # sessions list includes <name>
  agentbus park; "exit $LASTEXITCODE"      # parked <name>: only direct messages and @mentions wake it ...   exit 0
  Get-ChildItem (Join-Path $env:LOCALAPPDATA 'agentbus\park')   # one file
  agentbus unpark; "exit $LASTEXITCODE"    # prints nothing, exit 0; the file is gone
  agentbus park -as no-such-session; "exit $LASTEXITCODE"
  ```

  The last command prints `agentbus: "no-such-session" has no live session;
  register first (or check the name)` to stderr and `exit 2`.
- [x] A session started in `%USERPROFILE%` itself registers as
      `<user>-home` (check the case of `<user>` against `whoami`), not the
      bare user name.

  Passed 2026-11-30 (Windows 11 ARM VM, 1.23.1, from `!` commands in a
  Claude Code session, which run in Git Bash): `park` exit 0 and one park
  file (`nvuwg4tpfvug63lf`, the base32 of `micro-home`), `unpark` exit 0 with
  nothing printed and the file gone, `park -as no-such-session` exit 2 with
  the message above.

  ```powershell
  cd $env:USERPROFILE
  claude                      # then, in the session:
  # ! agentbus identity       -> ... the name parameter set to "<user>-home" ...
  # ! agentbus status         -> sessions: "  <user>-home (<context>) since ..."
  whoami                      # DOMAIN\user: <user> is the part after the backslash, same case
  ```

  Passed 2026-11-30 (Windows 11 ARM VM): `agentbus status` lists
  `micro-home (micro)` and `whoami` is `win11vm\micro`.

  `<user>` is `user.Current().Username` after the last backslash
  (`config.DefaultTUIName`), or `human` if the lookup fails. A
  `.local\agentbus.json` in the home folder overrides the name, and then
  this check does not apply.
- [x] Sleep and wake (ADR 0023; Windows wake detection is unit-tested
      only): a Claude Code session claims a task, Windows itself sleeps
      (Start, Power, Sleep; not a VM suspend) for over a minute, and after
      the wake the task is still claimed and `agentbus status` shows the
      same names.
      Passed 2026-12-18 (physical Windows 10 PC, amd64, agentbus 1.26.0 from
      winget, Claude Code 2.1.352): slept 5 min 40 s (Power-Troubleshooter
      event 1, 00:07:53 to 00:13:33 local). After the wake `sessions (1):`
      still listed `winsleep-test`, the same MCP server (pid 6300) held the
      maintenance lease, task 1 in `tasks/winsleep` was still `in_progress`
      owned by `winsleep-test`, and the session's `agentbus wait` was still
      running.

  1. In a registered session, create `tasks/winsleep` (`create_channel`),
     add one task and claim it (`task_claim`). Keep the session running:
     ADR 0023 detects the wake from a long-running process (its MCP
     server).
  2. `agentbus status > $env:TEMP\before.txt`, then put Windows to sleep for
     more than a minute.
  3. After the wake, wait about 15 seconds (heartbeat interval 10 s), then
     `agentbus status > $env:TEMP\after.txt; fc.exe $env:TEMP\before.txt $env:TEMP\after.txt`.
     The `sessions (n):` names are the same (the `since` times and the
     maintenance line may differ). Ask the session to run `task_list` on
     `tasks/winsleep`: the task is still `in_progress`, owned by the
     session. Failure signature: the task is `pending` again, or a session
     name gained a numeric suffix.

## Harness checks (park, ADR 0025)

Park relies on three harness behaviors that no test can confirm. Run each
on a host with that harness installed (any OS) and record the result.

- [x] Claude Code: does a background-task completion notification (the
      wake from a background `agentbus wait`) fire `UserPromptSubmit`? Park a
      session, send it a DM, and watch whether the park file in the data
      directory's `park/` disappears. If it does, the first DM wake unparks
      the session and park only holds until then.
      Result 2026-11-01 (Claude Code 2.1.316, macOS): yes. The session ran
      `agentbus park`, then a background task finished with no other input,
      and the park file was gone after the notification. A cross-session
      message also unparks. So park holds only until the first wake.
- [x] Grok: does a `UserPromptSubmit` hook in `~/.grok/hooks/agentbus.json`
      run? Add a hook that writes a marker file, submit a prompt, check the
      file. If not, Grok sessions are never unparked by a prompt.
      Result 2026-11-01 (grok 1.0.41, macOS, `grok -p`): yes, the marker
      hook ran.
- [x] Codex 0.163.0: does `UserPromptSubmit` in `~/.codex/hooks.json` run?
      Same marker-file check. If not, a Codex session unparks only through
      `register` or an MCP tool call.
      Result 2026-11-01 (codex-cli 0.166.0, macOS, `codex exec`): yes, but
      only for trusted hooks. The two existing `UserPromptSubmit` entries ran
      (`hook: UserPromptSubmit` twice in the output); the added marker hook
      did not, because Codex skips a hook whose hash has no
      `trusted_hash` under `[hooks.state]` in `~/.codex/config.toml`. A hook
      that `agentbus install` adds or changes stays inert until it is trusted
      in an interactive Codex session.

## Shared database guard (needs WSL2 in the VM)

Nested virtualization: the Mac (M4 Pro, macOS 27) exposes it in
Hypervisor.framework; enable it for the Windows 11 ARM guest in UTM 4.7.4
and confirm `wsl --install` succeeds. If UTM does not expose it, use a physical Windows
machine or a cloud Windows VM with nested virtualization.

Source: `internal/bus/boundary*.go`. `bus.Open` creates the directory and
then refuses it, so a refused run leaves an empty `agentbus-test` folder
(delete it). The refusal goes to stderr with exit code 1:
`agentbus: data directory <dir> is on <what>, across the Windows-WSL
boundary: the database must stay on one side (SQLite locking does not work
between Windows and WSL processes on one file); use a directory on this
side's own disk, for example <suggestion>`. The decision logic is covered
on macOS and Linux by `TestMountFSType`, `TestWSLMountRefusal`,
`TestWSLPathRefusal` and `TestBoundaryErrorText` (and `TestIsWSL` on Linux
only); these checks add the real mount table, the real `WNetGetConnectionW` and real symlink
resolution.

Install the Linux build matching the guest (arm64 on an ARM guest) inside
WSL per docs/install.md, then `agentbus version`.

- [x] In WSL: `findmnt -T /mnt/c -o FSTYPE` reports `9p` (or `drvfs`);
      record the value here: `9p`.
      Passed 2026-12-18 (physical Windows 10 PC, amd64, WSL2
      Ubuntu; native agentbus 1.26.0 from winget, WSL agentbus 1.27.0 from
      install.sh).

  ```bash
  findmnt -n -T /mnt/c -o FSTYPE     # expect 9p (drvfs on older WSL builds)
  ```
- [x] In WSL: `AGENTBUS_DATA_DIR=/mnt/c/Users/<you>/agentbus-test agentbus status`
      refuses with the boundary error naming the filesystem.
      Passed 2026-12-18 (physical Windows 10 PC, amd64, WSL2
      Ubuntu; native agentbus 1.26.0 from winget, WSL agentbus 1.27.0 from
      install.sh): "is on 9p (a Windows drive mounted in WSL)", exit 1; the
      `$HOME/agentbus-test` control exited 0.

  ```bash
  WINUSER="$(cmd.exe /c 'echo %USERNAME%' 2>/dev/null | tr -d '\r')"
  AGENTBUS_DATA_DIR="/mnt/c/Users/$WINUSER/agentbus-test" agentbus status; echo "exit $?"
  ```

  Expect stderr `agentbus: data directory /mnt/c/Users/<you>/agentbus-test is
  on 9p (a Windows drive mounted in WSL), across the Windows-WSL boundary:
  ... for example $HOME/.local/share/agentbus` and `exit 1` (`drvfs (a
  Windows drive mounted in WSL)` if the first check reported drvfs).
  Control, which must exit 0 and print a `data:` line:
  `AGENTBUS_DATA_DIR=$HOME/agentbus-test agentbus status; echo "exit $?"`.
  Clean up: `rmdir "/mnt/c/Users/$WINUSER/agentbus-test"; rm -rf ~/agentbus-test`.
- [x] Native Windows: `$env:AGENTBUS_DATA_DIR='\\wsl.localhost\<distro>\home\<you>\agentbus-test'; agentbus status`
      refuses with the boundary error.
      Passed 2026-12-18 (physical Windows 10 PC, amd64, WSL2
      Ubuntu; native agentbus 1.26.0 from winget, WSL agentbus 1.27.0 from
      install.sh): "is on a WSL distribution's filesystem", exit 1; the
      `$env:TEMP\agentbus-test` control exited 0.

  ```powershell
  wsl -l -q                                   # the distro name
  wsl -d <distro> -- true                     # make sure it is running
  $env:AGENTBUS_DATA_DIR = '\\wsl.localhost\<distro>\home\<you>\agentbus-test'
  agentbus status; "exit $LASTEXITCODE"
  ```

  Expect `agentbus: data directory \\wsl.localhost\<distro>\home\<you>\agentbus-test
  is on a WSL distribution's filesystem
  (\\wsl.localhost\<distro>\home\<you>\agentbus-test), across the Windows-WSL
  boundary: ... for example %LocalAppData%\agentbus` and `exit 1`.
  `\\wsl$\<distro>\...` is refused the same way. Control:
  `$env:AGENTBUS_DATA_DIR = "$env:TEMP\agentbus-test"; agentbus status`
  exits 0.
- [x] Native Windows, a drive mapped to `\\wsl.localhost\<distro>` (`net use
      W: \\wsl.localhost\<distro>`): `$env:AGENTBUS_DATA_DIR='W:\home\<you>\agentbus-test'; agentbus status`
      refuses.
      Passed 2026-12-18 (physical Windows 10 PC, amd64, WSL2
      Ubuntu; native agentbus 1.26.0 from winget, WSL agentbus 1.27.0 from
      install.sh): "is on drive W:, mapped to \\wsl.localhost\Ubuntu (a WSL
      distribution's filesystem)", exit 1.

  ```powershell
  net use W: \\wsl.localhost\<distro>
  $env:AGENTBUS_DATA_DIR = 'W:\home\<you>\agentbus-test'
  agentbus status; "exit $LASTEXITCODE"
  net use W: /delete
  Remove-Item Env:AGENTBUS_DATA_DIR
  ```

  Use a folder under your WSL home, not the drive root: a normal user
  cannot create folders in a distro's root, so the run would fail on
  directory creation before the boundary check. Expect `agentbus: data
  directory W:\home\<you>\agentbus-test is on drive W:, mapped to
  \\wsl.localhost\<distro> (a WSL distribution's filesystem), across the
  Windows-WSL boundary: ...` and `exit 1`.

## Packaging

- [x] `scoop bucket add ericfitz https://github.com/ericfitz/scoop-bucket && scoop install agentbus`
      installs; `scoop update agentbus` after stopping sessions upgrades.
      2026-11-30 (Windows 11 ARM VM): the install half passed (1.23.1, arm64
      zip, hash OK, `agentbus version` exit 0, `scoop uninstall` clean).
      Passed 2026-12-17 (Windows 11 ARM VM, no winget copy installed): 1.26.0
      installed from the bucket, then `scoop update agentbus` went 1.26.0 to
      1.27.0 (arm64 zip, hash OK); `agentbus version` printed 1.27.0, and
      `Get-Command agentbus -All` listed only the Scoop shim.

  ```powershell
  scoop bucket add ericfitz https://github.com/ericfitz/scoop-bucket
  scoop install agentbus
  agentbus version; "exit $LASTEXITCODE"       # the latest release, exit 0
  scoop list agentbus
  # once a newer release exists, with every agentbus process stopped (sessions, waits, the TUI):
  Get-Process agentbus -ErrorAction SilentlyContinue    # expect nothing
  scoop update; scoop update agentbus
  agentbus version
  ```

  To test the update without waiting for a release, install the previous
  version from the bucket by checking out its manifest in the local bucket
  clone, and restore the manifest before updating. Do not use
  `scoop install agentbus@<version>`: that installs from a generated
  manifest, and `scoop update` then compares against that same manifest and
  reports the old version as the latest.

  ```powershell
  $b = "$env:USERPROFILE\scoop\buckets\ericfitz"
  git -C $b log --oneline -3 -- bucket/agentbus.json   # pick the previous release's commit
  git -C $b checkout <commit> -- bucket/agentbus.json
  scoop install ericfitz/agentbus; agentbus version    # the previous release
  git -C $b checkout HEAD -- bucket/agentbus.json      # restore before any `scoop update`
  scoop update agentbus; agentbus version              # the latest release
  git -C $b status --short                             # expect nothing
  ```

  If a winget copy is also installed, `agentbus version` runs whichever is
  first on PATH: check `Get-Command agentbus -All` or uninstall one first.

  The manifest (`release/agentbus.scoop.json.tmpl`, published as
  `bucket/agentbus.json`) has `bin: agentbus.exe` and 64bit and arm64 URLs,
  so `scoop install` picks the guest's architecture. Scoop cannot replace
  a running exe, hence the stop-first note.
- [x] Before pushing new manifests to winget-pkgs, from an elevated
      terminal once: `winget settings --enable LocalManifestFiles`; then
      from a terminal that is not elevated (accept its one UAC prompt)
      `powershell -ExecutionPolicy Bypass -File release\test-winget.ps1 -ManifestDir release\winget\<version>`
      passes (validate, install for x64 and arm64, bare run exits 0,
      version, PE machine type, Defender scan, uninstall with nothing left).

  ```powershell
  # elevated, once
  winget settings --enable LocalManifestFiles
  # not elevated, from the repository root
  powershell -ExecutionPolicy Bypass -File release\test-winget.ps1 -SelfTest
  powershell -ExecutionPolicy Bypass -File release\test-winget.ps1 -ManifestDir release\winget\<version>
  # after a failed or interrupted run:
  powershell -ExecutionPolicy Bypass -File release\test-winget.ps1 -Cleanup -ManifestDir release\winget\<version>
  ```

  Passed 2026-11-30 (Windows 11 ARM VM, PowerShell 5.1) against the merged
  1.23.1 manifests fetched from microsoft/winget-pkgs into
  `release\winget\1.23.1`: `-SelfTest` 68 passed, 0 failed; the real run 23
  passed, 0 failed, exit 0 (x64 and arm64 installs, Defender scans clean).
  Two things to know: an agentbus already installed by winget makes the
  harness refuse to start, and `winget uninstall` leaves the user PATH entry
  behind, which `-Cleanup` removes (the harness notes this itself).

  `release\winget\` holds only 1.16.0 (ManifestVersion 1.12.0, which
  winget-pkgs now rejects) and 1.17.0 (1.28.0). komac-submitted releases
  leave no folder, so for a newer version build one by hand as in the next
  item and point `-ManifestDir` at it. Expect every step to print PASS and
  the script to exit 0 (the script's header lists the steps and time
  limits; `-TimeoutScale 2` helps on a slow VM).
- When `release.sh` prints "not submitting to winget" (komac would
      write a ManifestVersion older than winget-pkgs accepts), submit by
      hand: copy the latest `release\winget\<version>` folder (1.17.0 or
      newer, not 1.16.0) to the new version; update `PackageVersion`, the
      installer URLs and `InstallerSha256` values (from the release's
      `SHA256SUMS`), `ReleaseDate`, `ReleaseNotes` and `ReleaseNotesUrl`;
      keep every `ManifestVersion` at 1.28.0 or later
      (`WINGET_MIN_MANIFEST_VERSION` in `release.sh`); run
      `release\test-winget.ps1` on it as above; then sync your fork
      (`gh repo sync ericfitz/winget-pkgs`), commit the folder to a
      branch of it under
      `manifests/e/ericfitz/agentbus/<version>/` and open the pull request
      titled `New version: ericfitz.agentbus version <version>`.

  ```powershell
  gh release download v<version> --repo ericfitz/agentbus --pattern SHA256SUMS
  Select-String 'windows' SHA256SUMS         # the two InstallerSha256 values
  gh repo sync ericfitz/winget-pkgs
  gh pr create --repo microsoft/winget-pkgs --head ericfitz:<branch> --title 'New version: ericfitz.agentbus version <version>' --body 'New version of ericfitz.agentbus.'
  ```

  Only needed when the warning appears. The 1.20.0 through 1.23.0 pull
  requests merged through komac, so this path has not been run end to end.
- [x] `winget install ericfitz.agentbus` installs once the package is
      published. Passed 2026-11-30 (Windows 11 ARM VM, 1.23.1: `winget list
      agentbus` shows `ericfitz.agentbus` 1.23.1 from source `winget`,
      `agentbus version` prints 1.23.1; the uninstall step was not run).

  ```powershell
  winget install ericfitz.agentbus
  winget list agentbus                         # shows Id ericfitz.agentbus and the version just installed
  agentbus version; "exit $LASTEXITCODE"       # exit 0
  winget uninstall ericfitz.agentbus
  ```

  The package is published (1.23.0 merged 2026-11-30 in
  microsoft/winget-pkgs). Open a new terminal after the install: winget
  adds the alias under `%LocalAppData%\Microsoft\WinGet\Links`.
- [x] On a release made with `--windows-signing=on`:
      `Get-AuthenticodeSignature .\agentbus.exe` reports `Valid` with the
      expected signer, for the arm64 binary in the VM and for the amd64
      binary (downloaded zip), and SmartScreen does not warn on first run
      (it may warn until the signing identity has reputation).

  Ticked by Eric's decision of 2026-12-17 (#47): 2026-11-30, v1.23.1;
  recheck SmartScreen on a later release (it warned on 2026-11-30, below).

  Signing is set up (docs/release-signing.md; organization validation
  approved 2026-11-30) and v1.23.1 was released with `on`. On 2026-11-30
  the downloaded v1.23.1 zips were `Valid` for arm64 and amd64 (subject
  `CN=Trojan Unicorn Ventures LLC`, `timestamp: True`), and the installed
  winget copy was `Valid`. SmartScreen on a browser-downloaded zip, same day
  (Edge on the VM, arm64 zip, extracted through the shell so the exe carries
  `ZoneId=3`, launched with `explorer.exe`): Edge raised no download warning,
  but SmartScreen showed "Windows protected your PC ... prevented an
  unrecognized app from starting" (More info: publisher `Trojan Unicorn
  Ventures LLC`, Run anyway offered). That is the expected state until the
  signing identity gains reputation; the exe was not run. CI already checks `Valid`, the signer common name and a timestamp
  (`verify-signature` in `release-build.yml`); this check confirms it on a
  real download.

  ```powershell
  gh release download v<version> --repo ericfitz/agentbus --pattern 'agentbus-v*-windows-*.zip' --dir $env:TEMP\sigtest
  Expand-Archive "$env:TEMP\sigtest\agentbus-v<version>-windows-arm64.zip" "$env:TEMP\sigtest\arm64"
  Expand-Archive "$env:TEMP\sigtest\agentbus-v<version>-windows-amd64.zip" "$env:TEMP\sigtest\amd64"
  foreach ($a in 'arm64','amd64') {
    $s = Get-AuthenticodeSignature "$env:TEMP\sigtest\$a\agentbus.exe"
    "$a  $($s.Status)  $($s.SignerCertificate.Subject)  timestamp: $($null -ne $s.TimeStamperCertificate)"
  }
  ```

  Expect `Valid` for both, a subject containing `CN=Trojan Unicorn
  Ventures LLC`, and `timestamp: True`. For SmartScreen, download the zip in
  a browser (the Mark of the Web), extract it, and double-click
  `agentbus.exe` in Explorer; note whether a warning appears.
