# Cross-shell installation support (RES-1595)

Research on installing orq-cli outside zsh: other POSIX shells, and PowerShell on Windows.

## Current state

`install.sh` is a POSIX `sh` script run as `curl -fsSL https://cli.orq.ai/install.sh | sh`.
The shell you run it from does not matter: CI runs it under `dash`. What varies by
shell is one step only, the PATH edit at the end (`profile_for_shell`):

| Shell | PATH auto-config | File |
|-------|------------------|------|
| zsh | yes | `~/.zshrc` |
| bash | yes | `~/.bash_profile` on macOS if it exists; otherwise `~/.bashrc` |
| fish | yes | `~/.config/fish/config.fish` |
| anything else | no, prints the manual `export PATH=...` line | - |
| Windows / PowerShell | not supported, installer exits and points to npm | - |

So the ticket's "supports only zsh" is not accurate for the unix side: bash and fish
have PATH handling. The remaining gaps are:

1. Windows has no native installer. `install.sh` hard-exits on `MINGW*/MSYS*/CYGWIN*/Windows_NT`
   and tells the user to run `npm install -g @orq-ai/cli`. npm requires Node.
2. Niche shells (nushell, elvish, pwsh on macOS/Linux, tcsh, ksh) get no PATH edit,
   only the printed manual line.
3. On macOS, bash falls back to `~/.bashrc` when `~/.bash_profile` is absent.
   A login bash shell does not read that fallback, so its PATH is not updated.

## Windows: feasible now, nothing to build in the pipeline

The release already publishes everything a native Windows installer needs:

- `orq-win32-x64.exe` and `orq-win32-x64.exe.sha256` on every GitHub release
  (`release-pipeline.yml`), the same assets `install.sh` downloads for unix.
- The binary already targets PowerShell: `orq completion powershell` exists, and
  `orq doctor` has Windows-specific handling.

Only x64 is built. Windows on ARM runs the x64 binary under emulation, so the
installer targets x64 there too rather than refusing.

The missing piece is the installer script itself, plus hosting. See the prototype
at [`install.ps1`](../install.ps1) in this branch. It mirrors `install.sh`'s contract:

- resolve latest (GitHub API for stable, npm dist-tag for rc), or pin `-Version`
- download the exe, verify the published `.sha256` with `Get-FileHash`, refuse on
  mismatch, refuse a missing checksum on "latest" (allow only on a pinned old release)
- install to `$HOME\.orq\bin\orq.exe` (parity with the unix `~/.orq/bin`)
- add the dir to the user `Path` by editing its raw registry value, preserving
  `REG_EXPAND_SZ`, and notify running Windows applications of the change unless
  `-NoModifyPath`
- run `orq setup` unless `-NoSetup`
- same env vars as install.sh: `ORQ_CLI_VERSION`, `ORQ_CLI_CHANNEL`, `ORQ_CLI_INSTALL_DIR`, `ORQ_CLI_QUIET`

Early manual PowerShell 7 checks covered parsing, `-Help`, channel validation,
and release resolution. A Windows PowerShell 5.1 review found that GitHub's
`.sha256` response can arrive as bytes, and that `irm | iex` does not run a
script parameter block in an isolated scope. The installer handles the byte
response and uses a scriptblock invocation below. The `windows-latest` CI job
runs offline integration tests under Windows PowerShell 5.1 and PowerShell 7
for checksum acceptance and rejection, architecture and channel guards,
install, rollback, and PATH persistence. The Unix installer has a separate
Ubuntu job running under `dash`.

### Rollout status

1. Done: the release pipeline stamps and uploads `install.ps1` with its `.sha256`
   alongside `install.sh`.
2. Advertised at the release-asset URL, which needs no route outside this repo:
   `& ([scriptblock]::Create((irm https://github.com/orq-ai/orq-cli/releases/latest/download/install.ps1)))`.
   The README, `install.sh`'s Windows message and `--help` name it.
   `https://cli.orq.ai/install.ps1` still serves `install.sh` (the redirect lives
   outside this repo); once it gets an `install.ps1` route, switch the advertised
   URL to it.
3. The Windows job runs the offline integration tests under Windows PowerShell
   5.1 and pwsh 7, then the advertised one-liner against the live latest release
   (`-NoSetup -NoModifyPath`) and runs the installed `orq.exe`. Authenticode
   signing of the Windows executable is still open: a consumer antivirus
   quarantined an unsigned build during review.

## Other POSIX shells: low value, document rather than build

The unix installer already prints the manual PATH line for any shell it does not
recognise, so the binary is usable after one copy-paste. There is no shell
usage data in this repo to rank the remaining shells. Recommendation: leave
`profile_for_shell` as is and add a shell-specific case when a user need is
identified.

## Recommendation

- Ship the PowerShell installer (prototype + rollout steps above). Effort is small
  because the binary and checksum assets already exist.
- Leave the extra POSIX shells as manual-PATH; extend `profile_for_shell` on demand.
