# orq.ai CLI

Official command-line interface for the [orq.ai](https://orq.ai) API.

Manage prompts, agents, deployments, knowledge bases, evaluators, and the rest of the orq.ai platform from your terminal, CI, or scripts. Works against orq.ai SaaS out of the box and against self-hosted deployments with a single flag.

---

## Outline

- [Installation](#installation)
- [Quick start](#quick-start)
- [Authentication](#authentication), [Workspaces](#workspaces), [Projects](#projects)
- [Diagnostics](#diagnostics), [Command index](#command-index) and [Output formats](#output-formats)
- [Command reference](#command-reference)
- [Launch](#launch) coding agents through the gateway, and [orqi](#orqi)
- [Environment variables](#environment-variables)
- [Self-hosted orq.ai](#self-hosted-orqai)
- [Development](#development) and [License](#license)

---

## Installation

### npm (recommended)

```sh
npm install -g @orq-ai/cli
```

Requires Node.js 14 or newer. The matching native binary is downloaded automatically for your platform; no postinstall scripts or network downloads at runtime.

### curl | sh

```sh
curl -fsSL https://cli.orq.ai/install.sh | sh
```

Installs a raw binary to `~/.orq/bin/orq`, verifies it against the release's published per-asset `.sha256`, asks before adding the install directory to your shell profile (declining is fine — PATH just stays unset), and then runs `orq setup` to get you authenticated. Pass flags after `-s --`:

```sh
# pin a version
curl -fsSL .../install.sh | sh -s -- --version v0.1.0

# custom install dir (must be writable by the current user)
curl -fsSL .../install.sh | sh -s -- --install-dir /usr/local/bin

# just install: no profile edit, no setup
curl -fsSL .../install.sh | sh -s -- --no-modify-path --no-setup

# the pre-release line instead of stable
curl -fsSL .../install.sh | sh -s -- --channel rc
```

`ORQ_CLI_VERSION`, `ORQ_CLI_CHANNEL` and `ORQ_CLI_INSTALL_DIR` still work as equivalents of `--version`, `--channel` and `--install-dir`. `--channel` and `--version` together are an error, but an exported `ORQ_CLI_CHANNEL` is ambient config and is ignored rather than rejected when `--version` pins a release — that is the combination `orq update` passes. A checksum *mismatch* aborts the install, as does any failure to fetch the checksum other than a 404; releases published before the checksum assets existed simply skip verification with a notice.

### Windows (PowerShell)

```powershell
& ([scriptblock]::Create((irm https://github.com/orq-ai/orq-cli/releases/latest/download/install.ps1)))
```

The Windows counterpart of `install.sh`: installs `orq.exe` to `~\.orq\bin`, verifies it against the release's `.sha256`, adds that directory to your user `PATH`, and runs `orq setup`. Works in Windows PowerShell 5.1 and PowerShell 7. Options (`-Version`, `-Channel rc`, `-InstallDir`, `-NoModifyPath`, `-NoSetup`) go after the scriptblock:

```powershell
& ([scriptblock]::Create((irm https://github.com/orq-ai/orq-cli/releases/latest/download/install.ps1))) -NoModifyPath
```

npm (above) works on Windows too, as does the pre-built `orq-win32-x64.exe` (below).

### Pre-built release binaries

Grab a binary for your platform from the [Releases page](https://github.com/orq-ai/orq-cli/releases). Assets are named `orq-<os>-<arch>[.exe]`.

### Build from source

Requires Go 1.23 or newer:

```sh
git clone https://github.com/orq-ai/orq-cli.git
cd orq-cli
make build
./bin/orq --version
```

---

## Quick start

```sh
orq setup                # sign in, pick a project, wire up your coding agents
```

That is the whole first run. It signs you in, asks which project to work in when the workspace has more than one, creates an API key scoped to that project (reused on later runs), and wires your coding agents to orq. After that:

```sh
orq status               # verify identity, workspace and project
orq workspace list       # see available workspaces
orq prompts list         # run any generated command
orq doctor               # diagnose auth, config, and endpoint reachability
```

### `orq setup`

Setup authenticates the machine; wiring agents is `orq connect`:

```sh
orq setup                          # sign in, create the key, then offers to connect
orq connect                        # wire every detected agent through the gateway
orq connect codex kimi             # specific agents
orq connect codex gateway          # one capability: gateway, capture, skills or mcp
orq connect claude capture         # capture Claude Code sessions: native telemetry and the orq-trace plugin
orq connect claude mcp skills --local   # this project only (mcp and skills have a project scope)
orq connect --dry-run              # show the files that would change
orq connect status                 # show what is wired, change nothing
orq disconnect codex               # remove exactly what connect wrote
```

An interactive `orq setup` ends by offering to connect the agents it detects, so one command still takes a new machine to working. Non-interactive runs stop after the key and print `Next: orq connect` — in CI, compose the two: `orq setup --no-input --api-key "$KEY" && orq connect codex`.

Between signing in and creating the key, setup asks which project to work in. It skips itself automatically at zero or one project — there is nothing to choose — and never offers to create one. `--project <id|key|name>` pre-answers it for a non-interactive run; `--no-project` skips it and leaves the session unscoped. An `--api-key` run skips it entirely, since there is no session for a project choice to narrow.

Supported coding agents: `codex`, `opencode`, `kimi`, `kilo`, `pi`, `omp`. `claude` also gets persistent gateway wiring, opt-in: its gateway is never part of the default set, and `orq connect claude --gateway` writes the routing `orq launch claude` sets per session into `~/.claude/settings.json`, which every Claude Code session reads. It also receives `skills`, `mcp` and `capture`. `cursor` receives `skills` and `mcp` only: `orq connect cursor` writes the orq MCP server into `~/.cursor/mcp.json` and installs the skills where Cursor reads them. Gateway routing for Cursor is not wired. Cursor shares `.agents/skills` with the other agents that read it, so `orq disconnect cursor` without a capability removes those skills for all of them, as `orq disconnect codex` does; use `orq disconnect cursor mcp` to drop only the MCP entry.

Connect handles four capabilities: `gateway`, `otel`, `skills` and `mcp`. Name none and it writes the ones the agent can take. `orq connect claude mcp` writes the orq MCP server's URL into the agent's own config and **nothing else** — no key, no header, no bearer variable — and the agent logs in to that server itself; the command prints its login step. `pi` has no MCP support at all and says so rather than reporting a wire.

`orq connect claude capture` (`otel` still works) configures Claude Code's native OpenTelemetry metrics and logs in `~/.claude/settings.json` (or `$CLAUDE_CONFIG_DIR/settings.json`). It enables the OTLP exporters with `http/json` and derives the collector endpoint from the resolved server: `<server>/v2/otel`. The same `--server` > profile server > `ORQ_SERVER` > saved default precedence used by API commands applies. When a durable Orq key is available, its authorization header is stored in the user settings with restricted permissions; command output never prints it. A run without a key still configures the exporters and reports the missing authentication. Re-run connect after replacing the key or changing the server. If you edited the managed exporter settings by hand, disconnect first; reconnect refuses to overwrite those edits.

If the collector endpoint or authorization header was edited, disconnect disables native export and keeps the recovery record beside the settings file. Follow its instructions to resolve the changed fields before retrying; it never prints credentials.

This capability disables native trace export and installs the `orq-trace` plugin through Claude's plugin manager (`claude plugin install orq-trace --marketplace orq-ai/assistant-plugins --scope user`), so sessions started with plain `claude` are captured as coding threads, not only those started with `orq launch claude`. The plugin gets the same durable key as its sensitive `ORQ_API_KEY` option, passed on stdin, and its collector from `ORQ_OTLP_ENDPOINT`, which connect writes beside the native settings because Claude Code hides `OTEL_*` from hooks. A run on the login token installs the plugin without a key. A plugin you installed yourself is reported and left as is, and without the `claude` CLI on PATH the plugin step is skipped. `orq connect status` checks the native settings and the plugin connect installed. `orq disconnect claude otel` removes the Orq native exporter settings, uninstalls the plugin when connect installed it, and removes the `orq-claude-plugin` marketplace when connect added it and no other plugin comes from it; unrelated settings, hooks and plugin installations are preserved. After `orq setup` captures Claude Code, it offers to link commits in the current repository with `orq threads git setup`, and names the command instead when it runs under `--yes`, without a terminal, or outside a repository.

`--global` (the default) writes machine-wide, `--local` writes to this project: `mcp` goes into the agent's project config file (`.mcp.json`, `.codex/config.toml`, `opencode.json`, `kilo.json`, `.kimi-code/mcp.json`, `.cursor/mcp.json`), and `skills` into `./.claude/skills` for Claude Code and `./.agents/skills` for every other agent — the two directories `npx skills` uses, anchored at the directory you run from. Add the directories it writes to `.gitignore`; connect names them, and the links point into `~/.orq`. `gateway` and `otel` are machine-wide whatever the flag says. `--local` is refused from your home directory, where the config it would produce would follow you into every session started from home. A bare `orq disconnect` removes both scopes; a local install made from another directory is counted and left for a `--local` run from there. Codex loads its project config only for a repository marked trusted in `~/.codex/config.toml`; connect prints the line to add.

`orq connect status` prints what is wired, from both scopes: a table at a
terminal, JSON otherwise (the shape is in `orq connect status --help`). Its table
shows the abbreviated installed bundle version only when
`skills` is requested and a selected agent has a recorded permanent link visible
in the current global or local view. `orq doctor` shows the same version in its
skills check, and `orq doctor -o json` returns the full value at
`checks[id=skills].details.version`.

**Connect also registers orq as a model provider** for kimi, codex, opencode, kilo, pi, omp and claude, so their own LLM calls can route through the orq AI Gateway and show up in your traces. The provider is registered as an **available option, never the agent's default** — setup cannot guarantee `ORQ_API_KEY` is exported in every future shell, and an agent whose default points at a provider with no credential fails on every run. The exception is kimi, which fills its `default_model` only when the config has none. `orq launch <agent>` remains the way to get orq as the default for a session.

| Agent | Connect writes | Route through orq by |
|---|---|---|
| `kimi` | `[providers.orq]` + the model list into `~/.kimi-code/config.toml` | just running `kimi` (default filled when absent) |
| `codex` | a self-contained profile at `$CODEX_HOME/orq.config.toml` (default `~/.codex/`) | `codex --profile orq` |
| `opencode` | `provider` blocks in `~/.config/opencode/opencode.json` and an owner-only gateway key file beside it | picking an **Orq AI Gateway** model in the picker |
| `kilo` | `provider` blocks merged into `~/.config/kilo/kilo.json` | picking an **Orq AI Gateway** model in the picker |
| `pi` | an `orq` provider merged into `$PI_CODING_AGENT_DIR/models.json` (default `~/.pi/agent/`) | `pi --model orq/<model>`, or the `/model` picker |
| `omp` | `providers.orq` merged into `$PI_CODING_AGENT_DIR/models.yml` (default `~/.omp/agent/`), and the `orq-workspace` MCP entry into `$PI_CODING_AGENT_DIR/mcp.json` | `omp --model orq/<model>`, or the model picker |
| `claude` | the gateway routing (`ANTHROPIC_BASE_URL` and credential) in `~/.claude/settings.json`, only with `--gateway` | every `claude` session once connected |
| `copilot` | nothing — copilot's BYOK provider is env-only, one model per session | `orq launch copilot` |
| `gemini` | nothing — gemini reads a config home, not a provider registry | `orq launch gemini` |

`orq connect omp` wires the default agent dir only (`$PI_CODING_AGENT_DIR`, default `~/.omp/agent/`). omp's named profiles keep their own directories and ignore that variable, so a session started under a named profile does not see the provider or the MCP entry.

Models come from the live gateway catalogue (enabled chat models with tool calling), keyed by their canonical ref. The default the agent opens with is chosen from that ranking. `orq setup` sends no model call of its own: a probe would bill your credits and open a trace in your workspace to prove something you did not ask to have proven. Your first agent request is the test.

OpenCode gateway connections keep a plaintext copy of the selected durable API key in an owner-only file beside `opencode.json`. OpenCode reads the key from that file when you start it directly. Reconnect to refresh the key and use `orq disconnect opencode gateway` to remove it. The session capture plugin still reads `ORQ_API_KEY` from its environment.

Your API key is **not written into an agent config**, with one exception — those configs reference the `ORQ_API_KEY` environment variable. A gateway key minted from a browser login belongs to the server-keyed `~/.orq/sessions/<host>.json` login, stored with its tokens (see [OAuth device login](#oauth-device-login-interactive)); a saved API-key profile lives in `~/.orq/credentials.json`. Setup also writes the effective key to `~/.orq/env`, which it offers to source from your shell profile (`~/.orq/env.fish` for fish). These credential files are mode 0600.

The exception is kimi: version 0.34 reads a provider credential only as a literal in `config.toml`, ignoring both `${ORQ_API_KEY}` interpolation and an `env_key` indirection, so `~/.kimi-code/config.toml` holds the key itself. Setup writes that file mode 0600.

The key setup mints is scoped to the project you chose in the step above. That is what the coding agents use for model calls, so a config file another program reads — `~/.kimi-code/config.toml` included — can no longer reach the rest of the workspace. It does not scope the agents' MCP tools: those authenticate to the orq MCP server over OAuth, independent of the API key.

Setup flags: `--workspace <key>` (activate a workspace), `--project <id|key|name>` (pre-answer the project step), `--no-project` (skip the project step, leave the session unscoped), `--api-key <key>` (use this key instead of logging in and creating one), `--subscription` (bill routed model calls to your own subscription where one is supported; every other agent bills to the orq workspace), `-i` (revisit inferred workspace and API-key choices), `--no-input` (never prompt; missing values become errors).

Connect and disconnect take agents and capabilities as arguments, plus:

| Flag | Effect |
|---|---|
| `--api-key <key>` | Use this key instead of the selected credential. Gateway wiring may save a copy for the agent. |
| `--subscription` | Bill routed model calls to your own subscription where one is supported (`claude` keeps its Claude login, `codex` keeps its ChatGPT login); every other agent bills to the orq workspace. Implies `--gateway` (connect only) |
| `--dry-run` | Show the files that would change, write nothing (connect only) |
| `--yes` | Act on every detected agent without asking |

Re-running the wiring after installing a new agent is just `orq connect <agent>`; it reuses the key setup saved rather than creating another, unless that key is not for your active project: then it creates one that is and moves every agent already wired to it. Not to be confused with `orq agents`, which manages Orq Agents in your workspace; connect wires the coding-agent CLIs on this machine.

Every provider config resolves to one absolute path, so the gateway has no project-versus-home scope to choose; `--global` and `--local` act on `mcp` and `skills` only.

---

## Authentication

Two ways in. A browser login is an account on a server and sees every workspace
that account can; a profile is one saved API key. `--profile` selects a profile
and nothing else.

### OAuth device login (interactive)

```sh
orq auth login
```

Walks you through a browser device-authorization flow, stores the login in
`~/.orq/sessions/<host>.json` (`my.orq.ai.json` for the hosted service), and
picks an active workspace. Re-running `orq auth login` refreshes it. Sign out
with `orq auth logout`.

The login's tokens (refresh token, access tokens, the gateway key `orq setup`
mints) go to the OS credential store: the login Keychain on macOS, the Secret
Service via `secret-tool` on Linux when a keyring is running. The session file
then keeps only non-secret state, so `orq auth sessions` still reads it. A file
from an older version moves its tokens into the store on the next command.
**Windows has no store backend yet**, so there, and on a Linux machine with no
running keyring, the tokens stay in the 0600 session file as before. Set
`ORQ_CREDENTIAL_STORE=file` to keep them in the file on any platform; a login
whose tokens are already in the store then needs one `orq auth login`, and orq
prints the command that removes the copy left in the store. `orq doctor`
reports where the tokens actually are, and warns if any session file still
holds them while a store is available.

Another program can reuse the login by asking for its token instead of reading
that file: `orq auth token` prints the access token for the active workspace
and project (or the ones `--workspace` / `--project` name), refreshed when
needed, and `orq auth token -o json` adds its expiry, workspace, project and
server. The token is only valid against that server and lasts about an hour,
so ask again rather than storing it; `--refresh` forces a new one after an
`authz_stale` answer.

```sh
curl -H "Authorization: Bearer $(orq auth token)" https://my.orq.ai/v2/projects   # hosted service
```

A second server is a second login, selected the way every other command selects
a server:

```sh
orq auth login --server https://orq.acme.internal
orq --server https://orq.acme.internal prompts list
orq server set https://orq.acme.internal     # make it the default
```

### API key (headless / CI)

```sh
export ORQ_API_KEY=sk_live_...
orq agents list
```

For several keys, save each as a profile and pick one per call, or persist the
pick:

```sh
orq auth profile add ci --api-key-file ci.key   # `-` reads the key from stdin
orq --profile ci agents list
orq auth profile use ci
orq auth profile current
orq auth profile clear
```

The key is read from a file rather than typed as an argument: a secret on the
command line lands in your shell history and in `ps`. Omit `--api-key-file` on
a terminal and the CLI prompts for it without echo.

While a profile is in force the login session is not consulted: `--workspace`
has no effect and `orq whoami` reports the profile. `--profile ""` turns a
persisted pick off for one call.

---

## Workspaces

```sh
orq workspace list         # list workspaces available to the active identity
orq workspace use <key>    # switch active workspace (persists in the session)
orq status                 # current user + active workspace + active project + server + credential in use (alias: orq whoami)
```

---

## Projects

Projects organize resources within a workspace. Selecting one narrows the session, not just the display: reads and creates are both scoped, with no per-command flag needed.

```sh
orq projects list                # list projects in the active workspace
orq projects use <project>       # select the active project, by id, key or name (persists in the session)
orq projects use                 # no argument at a terminal opens a picker; otherwise prints the active project
orq projects use --clear         # unset the active project
```

Selecting a project exchanges the session's access token for one scoped to it — `POST /v2/auth/access-token` takes the `project_id` and returns a token whose `projects` claim carries only that project. The server enforces the scope on both reads and creates: `orq agents list` goes from 112 agents workspace-wide down to the 9 that belong to the selected project, and `orq agents create` with no `--project-id` lands there.

For a single invocation without switching the session, pass `--project <id|key|name>` (env `ORQ_PROJECT`) on any command. Under an explicit API key there is no session token to narrow, so `--project` fills the command's own `--project-id` instead — an explicit `--project-id` always wins over it. An API command without a `--project-id` flag, such as `orq agents list`, cannot be narrowed this way: it runs with the key's own project scope and warns on stderr that `--project` has no effect. Resolution order, highest first: the command's own `--project-id`, `--project`/`ORQ_PROJECT`, the session's active project, the workspace's default project.

`orq switch [workspace] [project]` walks both selections in one command. Switching workspaces clears the active project, since a project belongs to the workspace it was chosen in — `orq workspace use <other>` does the same, and `orq workspace use` on the workspace already active leaves the chosen project alone, because it only ever writes the workspace. `orq switch` has no such exemption: naming a workspace tells it to rewrite both halves, so `orq switch <already-active>` re-runs the project selection too.

Without a terminal, `orq switch` needs both halves named — `orq switch <workspace> <project>`. It rewrites your whole identity, so guessing at either half would replace a deliberately chosen project with the workspace default and report success. To move workspace alone, use `orq workspace use <workspace>`, which leaves the project untouched and re-asserts rather than failing when given no argument. Neither restriction applies at a terminal, where both commands open a picker.

---

## Diagnostics

```sh
orq doctor
orq doctor -o json        # machine-readable
orq doctor --fix           # chmod the credential paths the permissions check flags (Unix; exits 1 if a repair fails)
orq doctor --strict        # also exit 1 when no credential is configured
```

`doctor` exits 1 when a check fails (a session it cannot load, a rejected
credential) and 0 otherwise; being offline does not count. Having no credential
at all (no session, no API key) is only a warning and exits 0 unless you pass
`--strict`. Other warnings, such as an unwired MCP entry or outdated skills,
exit 0 even with `--strict`.

`doctor` reports:

- CLI binary + runtime (version, orq API version, platform/arch)
- Active profile or session file path
- Resolved `api_base_url`, `v1_base_url`, `auth_base_url`, `profile_base_url` with their *source* (flag, profile, env, config, default; `v1_base_url` and `profile_base_url` may also report session or derived)
- Auth status (authenticated / misconfigured / missing / invalid / unreadable), user email, active workspace
- Reachability probes against each endpoint
- Bootstrap token freshness
- Credential file permissions under `~/.orq` (Unix only) — group- or other-accessible paths only; a clean tree is not reported.
  Symlinked paths are judged on their target, and the finding names that target as well as the path under `~/.orq`. `--fix` chmods them (0600 files, 0700 directories); without it doctor only reports. A `--fix` run that could not repair something exits `1`; a run that only reports findings exits `0`. On Windows `--fix` is rejected — the bits it repairs do not exist there.

---

## Command index

```sh
orq commands -o json | jq -r '.commands[].path'   # every runnable command, path and short help only
orq commands traces list-spans -o json            # the full entry for one command, flags included
orq commands traces -o json                       # a group lists its subtree the slim way
orq commands --flags -o json                      # the full entry for every command
orq --help -o json                                # same as `orq commands`; `orq <cmd> --help -o json` same as `orq commands <cmd>`
```

The result has `global_flags`, the flags every command accepts (`-h/--help`
among them), `body_flags`, the request-body flags (`--stdin`, `--from-file`,
`--example`) of every command marked `"body_input": true`, and `commands`.

By default each command has only `path` and `short`. A full entry adds `use`,
`args` (the usage line after the name), `aliases`, `group` (its help section),
`runnable`, `deprecated`, `body_input` and `flags`, its own flags (`name`,
`shorthand`, `type`, `default`, `usage`). Empty values are left out, and so is a
bool's `false` default. A command whose body flags differ from `body_flags` keeps
them in its own `flags`. Hidden commands are left out, and asking for one is a
usage error. Flags are not marked required: generated commands list their
required body fields in `orq <cmd> --help`.

Only a machine format typed as `-o` turns `--help` into the index, and
`orq -o json` with no command is the same as `orq --help -o json`.
`ORQ_OUTPUT_FORMAT` and `orq default-format` leave help as text. `orq --version -o json`
prints the same object as `orq version -o json`.

---

## Output formats

```sh
orq agents list                             # table at a terminal, JSON when piped
orq agents list --output-format toon        # TOON
orq agents list --output-format json        # JSON (or the -o json shorthand)
orq agents list --output-format yaml        # YAML
orq agents list --columns id,display_name   # pick table columns
orq agents list -j 'data[].display_name'    # JMESPath query
```

Persist a new default:

```sh
orq default-format json
```

### Superset worktrees

Setup runs `go mod download` and `make build`; the run action runs `make build`
and exits without launching the CLI.
Teardown archives modified tracked files and untracked, non-ignored files to
`$HOME/.superset/archive/orq-cli/<worktree>-<timestamp>` (or
`SUPERSET_ARCHIVE_ROOT`), then removes rebuildable `bin/`. Ignored files,
including credentials, are excluded. Archive write failures stop teardown before
cleanup. Try the scripts in a disposable git worktree; invoking teardown directly
does not verify that Superset runs the hook during workspace deletion.

`orq traces conversation` (alias `conv`) is the one command where `-o` takes
a different set of formats: `xml` (the default, a readable render),
`markdown`, `json`, `yaml` and `toon`. It refuses `-o table` — a conversation is nested (messages holding
content parts, tool calls, reasoning) and has no columns to lay out.

`-o` is also the only way to ask it for a format. Neither `ORQ_OUTPUT_FORMAT`
nor the config file reaches it: both state a standing default for every command
in a shell or on a machine, so one of them naming `json` would swap out the
render a person came to read, and `xml` and `markdown` are not values the rest
of the CLI accepts at all — a config file naming either fails every command,
this one included. Ask this command with `-o`.

### Stability: what scripts may depend on

`-o json` on stdout is the only stability-guaranteed machine contract; its
shape follows the orq API response behind the command. The table a terminal
gets, and TOON, are presentation-only and may change rendering between
releases. Exit codes are `0` success, `2` a bad invocation (usage error: bad
flag or value, unknown command/subcommand, or a destructive command refused
without `--force` in a non-interactive shell), `1` any other failure, `130`/`143`
on SIGINT/SIGTERM, and errors go to stderr. A destructive prompt the user
declines in a terminal exits `0` (a choice, not a failure). The full contract,
including how
command/flag removals are announced, lives in
[docs/stability-contract.md](./docs/stability-contract.md). The command surface itself is tracked in
[`surface.json`](./surface.json), which CI keeps in lockstep with the code so
surface changes are always a reviewed diff.

---

## Command reference

### Built-in commands

| Command | Purpose |
|---|---|
| `orq setup` | First-run onboarding: auth, API key, coding agents |
| `orq auth login` | OAuth device login |
| `orq auth logout` | Revoke refresh token, clear local session |
| `orq auth whoami` | Show current identity (alias: `orq whoami`) |
| `orq auth sessions` | List saved logins, one per host |
| `orq auth token` | Print the browser login's access token (`-o json` adds expiry and scope) |
| `orq auth profile add\|list\|current\|use\|clear` | Save and select API-key profiles |
| `orq workspace list` | List workspaces |
| `orq workspace use <key>` | Switch active workspace |
| `orq projects list` | List projects in the active workspace |
| `orq projects use [project]` | Switch active project, by id, key or name (`--clear` unsets it) |
| `orq status` | Show active user, workspace, project, server and the credential in use (alias: `orq whoami`) |
| `orq switch [workspace] [project]` | Switch active workspace and/or project in one command |
| `orq doctor` | Diagnose config, auth, reachability (`--fix` repairs loose credential permissions) |
| `orq update` | Update this binary to the latest release (`--check` reports only) |
| `orq version` | Print the CLI version, the orq API version it was built against, and the install method |
| `orq commands [path...]` | List the commands for scripts and agents; a command path or `--flags` gives usage, group and flags (see [Command index](#command-index)) |
| `orq request <method> <path>` | Raw API escape hatch (uses configured auth) |
| `orq server list` | List OpenAPI-registered servers |
| `orq completion bash\|zsh\|fish\|powershell` | Generate shell completions |
| `orq default-format <json\|yaml\|toon\|table>` | Persist a default output format |
| `orq launch <agent>` | Launch a coding agent routed through the AI Router (see [Launch](#launch)) |
| `orq orqi` | Run orqi, the orq.ai assistant, installing it on first use (see [orqi](#orqi)) |
| `orq mcp` | Serve the API as MCP tools on this machine (see [Local MCP server](#local-mcp-server)) |
| `orq threads git setup\|remove\|status\|notes` | Link a repo's commits and merges to the coding-agent threads that made them (`--repo DIR`; `--dry-run` on `setup` and `remove`) |

### Resource commands

Use `--help` on any group for the full surface (inputs, body fields, examples):

```text
orq agents                   orq identities             orq rerank
orq annotations              orq images                 orq responses
orq audio                    orq knowledge-bases        orq router
orq chat                     orq memory-stores          orq router-guardrail-rules
orq chunking                 orq models                 orq router-policies
orq completions              orq moderations            orq router-routing-rules
orq contacts                 orq prompts                orq tools
orq datasets                 orq remote-configs
orq deployments              orq embeddings
orq evaluators               orq feedback
orq files                    orq human-evals
orq human-review-sets
```

**Deleting requires confirmation.** Generated `delete` commands prompt before
acting, and refuse to run when there is no terminal. Pass `--force` to skip the
prompt — scripts and CI need it:

```sh
orq datasets delete <id>           # asks first
orq datasets delete <id> --force   # required in CI
```

### Local MCP server

`orq mcp` serves the API as MCP tools over stdio, for agents such as Claude Code and Cursor. It runs on this machine and is a different server from the hosted orq MCP server at `<host>/v2/mcp`.

The API key or login that `orq mcp` runs with decides what each tool call can do. Give the agent a key with only the permissions it needs. When the key lacks a permission, the tool returns the API's 403, which names the missing permission where the API reports it.

`--read-only` (only tools for GET and HEAD operations), `--groups` and `--tools` choose which tools the agent sees. They keep its context small and guard against accidental writes, but they do not change what the key can do.

```sh
claude mcp add orq -- orq mcp --read-only --groups traces,datasets
```

---

## Launch

`orq launch <agent>` starts a coding-agent CLI preconfigured to route model calls through the orq.ai AI Router — one command, no manual env or config wiring. Authenticate first with `orq auth login` (or export `ORQ_API_KEY`). Claude Code can use its own login for model calls with `--no-gateway`.

```sh
orq launch claude                 # Claude Code, with model calls through the orq AI Router
orq launch claude --no-gateway    # ...on your own Anthropic login instead
orq launch claude --capture off   # ...without capturing the session in your workspace
orq launch codex                  # OpenAI Codex CLI
orq launch opencode               # OpenCode
orq launch kilo                   # Kilo CLI (OpenCode fork)
orq launch kimi                   # Kimi Code
orq launch pi                     # Pi Coding Agent
orq launch omp                    # oh-my-pi (omp)
orq launch copilot                # GitHub Copilot CLI
orq launch gemini                 # Gemini CLI
```

The agent CLI itself must be installed — each subcommand prints an install hint when it is missing. All requests appear in your orq.ai traces and logs like any other gateway traffic.

**Launch follows the workspace you are in now.** If `ORQ_API_KEY` holds the key `orq setup` minted and you have since run `orq workspace use <other>`, launch uses the workspace you switched to for that run and says so, rather than silently running against the one the key was minted for. Nothing on disk changes: the agent's own config, `~/.orq/env` and `credentials.json` are untouched. A key you exported yourself still wins outright — its workspace is unknowable, so CI and bring-your-own-key setups are unaffected.

Agents use the key they were wired with, which belongs to one project. `orq switch`, `orq projects use` and `orq auth login` move already wired agents to the active project with a new key, and `orq connect` does the same if that failed; `orq workspace use` moves them at the next project choice. Sessions already running keep the old key. `orq connect status` names the workspace each agent was wired for, and `orq doctor` says so too when it differs from your active one, with the commands to move it.

The [orq MCP server](https://my.orq.ai/v2/mcp) is wired by default, per session, using the agent's native mechanism; `--no-mcp` declines. No credential is written: the agent authenticates to that server itself, through its own browser login. A persistent entry from `orq connect` suppresses the session wire for agents that support that check; kimi and omp still get session entries. omp preserves a same-named user entry, and its linked `mcp.json` takes precedence over the session `.mcp.json`. Point elsewhere with `ORQ_MCP_URL` (under `--mcp-auth env`, it must match the API base scheme, host and port). pi has no built-in MCP support (extensions only), so nothing is wired there. MCP tool calls share the free plan's daily request quota with model calls; `--no-mcp` keeps the quota for model calls.

For a run with no browser, `--mcp-auth env` (claude, codex, opencode, kilo, gemini) makes the session's entry name `ORQ_API_KEY`, the variable and never its value, and that entry then takes precedence over a persistent one. It never offers a browser login, so log in first or export a key. It refuses an `ORQ_MCP_URL` whose scheme, host or port differs from the API base, because the credential would go there: unset the variable or drop the flag. It needs a workspace API key with the permissions of the tools you call: the key `orq setup` saves holds only gateway access and model read, and launch uses that saved key unless a profile is active or you export another. Launch leaves tool approval to the agent, so a headless codex or gemini run also has to approve the tools it calls, for example `-- -c 'mcp_servers.orq-workspace.tools.list_traces.approval_mode="approve"'` on codex or `-- --allowed-tools mcp_orq-workspace_list_traces` on gemini (checked on gemini-cli 0.58.0, which marks that flag deprecated in favour of its policy engine). Claude Code caches `needs-auth` per server name in `~/.claude/mcp-needs-auth-cache.json`, so straight after a plain `orq launch claude` in the same home, `--mcp-auth env` can still report it for a while; on Claude Code 2.1.281 the entry was gone within the hour.

To find or tag one run, `--thread-id <id>` and `--metadata <key=value>` (repeatable) send `X-ORQ-THREAD-ID` and `X-ORQ-METADATA-<key>` on the agent's model calls, on the same five agents. They reach gateway calls only: a claude session trace from `--capture` keeps its own session id. They need gateway routing, so a claude launch with a provider switch such as `CLAUDE_CODE_USE_BEDROCK` turned on in the shell refuses them too. Launch reads the shell only: a switch in the `env` block of a Claude Code settings file is not seen, and the tags are then lost, so keep it out of those files for a tagged run. Launch refuses what the gateway would drop or cut without an error: more than 20 metadata keys, a key over 64 characters or with anything but letters, digits and inner hyphens, and a value over 256 characters. A thread id is capped at 256 characters as well. Values must be printable ASCII without `,`, `{` or `}`, and metadata keys that the gateway reads itself, such as `user-agent` or `repo`, are refused. Metadata keys read back in lowercase. gemini-cli sends no session id of its own, so a gemini launch with no thread id gets a generated one, printed on stderr. A headless codex run also comes back ungrouped today, so pass `--thread-id` there. Launcher flags go first, so `orq launch claude --thread-id run-1 -- -p "hi"` rather than after `-p`.

A launched omp session normally keeps your providers, MCP servers, logins,
settings, skills, extensions and sessions. It merges orq into a session copy
of `models.yml` and adds the orq MCP entry through a session `.mcp.json`; your
existing config files are not rewritten. The MCP login is shared with plain
omp, so `/mcp` is needed once, not per session.

For a fresh or partly configured omp installation, launch creates persistent
`agent.db` and `sessions/` entries in your omp agent directory before linking
them into the session. Logins and conversations therefore survive cleanup.
The default `~/.omp/agent` is treated as omp's even if it still has legacy
`models.json`; its providers are retained when adding orq. The pi-owned
directory check applies only outside that default location.

If symlink creation fails — for example, on Windows without symlink
privileges — launch warns and uses an isolated orq-only session instead of
aborting. Your own providers, settings, MCP servers and login state are not
carried over in that fallback, and its session history is discarded on exit.
A malformed user `.mcp.json` is ignored for the launched session, matching
omp's own reader; the original file is left untouched.

If `OMP_PROFILE` or `PI_PROFILE` is set, launch warns and selects the default
omp profile for this session so its temporary config is used. For more
flexible persistent wiring, use `orq connect omp`, then start omp normally.
Named profiles need their own directory wired; connect does not resolve them
automatically.

orq's skills are linked into the agent's skills directory under the directory you launch from (`./.claude/skills`, `./.agents/skills`) **for the session only**, and under your home directory when launched from there; nothing is installed permanently. Opt out with `--no-skills`. `ORQ_SKILLS_URL` pins your own plugin zip instead, which claude then fetches with `--plugin-url`.

### Claude Code: `--gateway`, `--no-gateway` and `--capture`

`orq launch claude` routes Claude Code's model calls through the orq AI Router and picks no model for it, so a `/model` choice survives a restart. Gateway routing and session tracing are on, like MCP and skills:

- Tracing turns on Claude Code's metrics and logs export to `<host>/v2/otel` and loads the `orq-trace` plugin for that session only, through `--plugin-dir`. The plugin ships inside the binary and writes the session's spans; Claude Code's own trace exporter stays off so it does not create duplicate session spans. The plugin itself is never installed into `~/.claude`, and its hooks need `node` on PATH. If you already have `orq-trace` installed and enabled, the launcher uses your copy instead of loading a second one. `--capture off` (or `--no-otel`) loads no plugin and leaves Claude Code's own telemetry off, so the session is uncaptured. `--capture local` is reserved until the local catalog exists. `orq connect claude otel` configures native metrics and logs for sessions started directly with `claude` **and** installs the `orq-trace` plugin through Claude's plugin manager, so sessions started with plain `claude` are captured too. A separately installed trace plugin remains under Claude Code's plugin manager.
- `--gateway` explicitly selects the default routing through `<host>/v3/anthropic`, where usage bills to the workspace the launcher names. `--no-gateway` keeps model calls on your own Anthropic login. No model is forced, and the launcher sets no `ANTHROPIC_DEFAULT_*_MODEL` tier: Claude Code resolves `/model opus|sonnet|haiku` to current model ids itself and the gateway serves them. This was checked with Claude Code 2.1.330. An older Claude Code resolves the tiers to older models without an error (2.1.281 sends haiku as `claude-haiku-4-5-20251001` and sonnet as `claude-sonnet-5`); update it, or export the tier variable with a bare id such as `claude-opus-5-5` to pin a model.

With default routing and capture the plugin records the session's events and the AI Router records each model call, and the router's calls attach to the events. `--capture off` leaves the router's record only.

### Restore claude.ai chats in Claude Desktop

Choose one path on macOS. **Claude Desktop can fetch your chats after you approve a one-time export in your browser.** To restore from the terminal with Orq, download your export ZIP first. Signing in to Claude Code does not authorize an export.

#### Use Claude Desktop’s import wizard

Open Claude Desktop with the destination gateway profile. Go to **Settings → Import & export**, or open that page from Terminal with the macOS shortcut below.

```sh
open "claude://claude.ai/settings/import"
```

The shortcut only opens settings. If **Import…** is missing, check that the gateway profile has `claudeAiImport.enabled` set to `true`. For a managed profile, ask your administrator to enable it.

1. Click **Import…** and choose **Sign in to claude.ai…**. Desktop generates the approval link and opens your browser.
2. Sign in to the account that owns the chats, choose the organization if prompted, and click **Authorize** for **Claude Desktop Import**. This approves one export.
3. Return to Desktop and click **Fetch export**. Check the account and chat count, then click **Continue**.
4. Skip **Cowork & Code** if you only want your claude.ai history. Review the selection and click **Import**.

That completes the [Desktop import](https://claude.com/docs/third-party/claude-desktop/import). The approval stays with Desktop. You can skip the Orq ZIP prompt by pressing Enter.

#### Restore a downloaded ZIP with Orq

1. In [claude.ai → Settings → Privacy](https://claude.ai/settings/data-privacy-controls), choose **Export data** and confirm. Personal plans, including Max, support exports. Team and Enterprise workspace owners must allow member exports.
2. Download all ZIPs from the email while signed in to the same account. [The download link expires after 24 hours](https://support.claude.com/en/articles/9450526-export-your-claude-data) and may work only once. Keep the ZIPs.
3. Open Claude Desktop once in the destination gateway profile, then quit Desktop. Install Claude Code if needed. Orq uses its local converter.
4. Preview the import, verify the gateway and chat counts, then restore. Replace the sample path with your ZIP. For split exports, repeat `--import-desktop-history` for each ZIP in both commands.

```sh
orq launch claude --import-desktop-history ~/Downloads/export.zip --dry-run
orq launch claude --import-desktop-history ~/Downloads/export.zip --enable-desktop-import
```

The first interactive `orq launch claude` also offers to restore a ZIP when it detects a local Desktop gateway profile. If local import is unset, Orq asks for a separate y/N confirmation before enabling it, the same change as `--enable-desktop-import`. Declining skips the import. A failed Desktop import is offered again on the next launch. Orq backs up the profile before changing it. It only enables import for unmanaged gateway profiles using a credential helper. It respects explicit disables and refuses managed profiles and organization allowlists that require sign-in.

Reopen Desktop in gateway mode. Choose **Trust and resume** only for chats you trust. Resuming can send earlier messages to the configured gateway. Orq skips existing sessions, including those continued after an earlier import.

The Orq restore is experimental. It preserves transcripts, titles and timestamps. It leaves project organization, instructions, attachments, connectors, Desktop’s import history and cloud data unchanged. It relies on internal formats verified with Claude Desktop 19.9903.1 and Claude Code 2.1.330. Future versions may change them.

#### Experimental direct download with Orq

`auto` requires a separate OAuth client approved by Anthropic for `user:data_export` and loopback callbacks. Orq ships without one. Availability to third-party apps is unconfirmed, and the direct download has only been tested with simulated export responses. If you lack an approved client, use one of the paths above.

If your organization has an approved client, set `ORQ_CLAUDE_EXPORT_CLIENT_ID` to its public client ID. Quit Desktop and run the following command, or type `auto` at the Desktop import prompt.

```sh
orq launch claude --import-desktop-history auto --enable-desktop-import
```

Leave the terminal running. Open the printed link in a browser on the same Mac, verify the requesting app and source account, then click **Authorize**. Return to the terminal. Orq waits for the export, downloads up to 2 GiB into private temporary storage, restores the chats and removes the download. For a preview, a delayed or email-only export, or a larger download, use the ZIP commands above.

### Import into Claude Code instead

For terminal sessions, use the separate Claude Code destination. The first plain interactive launch offers this destination when Desktop gateway mode is absent.

```sh
orq launch claude --import-history ~/Downloads/export.zip --dry-run
orq launch claude --import-history ~/Downloads/export.zip
cd ~/.orq-claude-history && orq launch claude --capture off -- --resume
```

This writes resumable transcripts to Claude Code's session store (respecting `CLAUDE_CONFIG_DIR`) and project files under `~/.orq-claude-history`. Review project instructions before using them. The gateway still records model calls with session capture off.

### Shared flags

| Flag | Description |
|---|---|
| `--model <id>` | Gateway model id, e.g. `anthropic/claude-sonnet-5-5` |
| `--models <list>` | Extra model ids: comma-separated or JSON array (opencode, kilo, kimi, pi, omp) |
| `--base-url <url>` | Override the gateway base URL |
| `--no-fetch-models` | Skip fetching the enabled-model catalog |
| `--mcp` | Wire the orq MCP server (workspace tools) into the agent — the default |
| `--no-mcp` | Do not wire the orq MCP server for this session |
| `--mcp-auth <mode>` | How the orq MCP server authenticates: `oauth`, the default, or `env` for a run with no browser (claude, codex, opencode, kilo, gemini) |
| `--thread-id <id>` | Group this session's model calls under one thread id (same agents) |
| `--metadata <key=value>` | Tag this session's model calls; repeatable (same agents) |
| `--no-skills` | Do not link orq's skills into the agent for this session |
| `--gateway` | claude only: route model calls through the orq AI Router, onto workspace billing — the default |
| `--no-gateway` | claude only: keep model calls on your own Anthropic login |
| `--subscription` | claude and codex only: bill routed model calls to your own subscription login (Claude, ChatGPT) instead of the orq workspace; only models that subscription serves (`anthropic/`, `openai/`) are used. Other agents refuse the flag; the agent's own flag of that name goes after `--` |
| `--capture <mode>` | claude only: `workspace` captures the session in your workspace — the default; `off` does not capture it |
| `-p, --prompt <text>` | One-shot prompt, mapped to the agent's own syntax |
| `--dry-run` | Print the resolved command and env (key redacted) without launching |

There are two layers of flags. Global `orq` flags such as `--profile` and `--server` must appear before the agent name — either side of the `launch` word works, so `orq launch --profile acme --server https://orq.acme.internal kimi` and `orq --profile acme launch kimi` both select the profile and host. Once the agent name appears, those global flags belong to the agent and are forwarded verbatim. Launcher-specific flags in the table above (`--model`, `--mcp`, `--dry-run`, etc.) are recognized at the start of the agent's arguments; after the first agent-owned argument, everything goes to the agent untouched. A leading `--` ends launcher-specific parsing explicitly:

```sh
orq launch claude -- --resume
orq launch codex -- exec --full-auto "fix the build"
orq launch codex --dry-run --sandbox read-only   # --sandbox is codex's; put launcher flags first
```

### Running locally

The agent runs directly on your machine, with full access to your filesystem, shell, and network — the same access it has when you start it yourself. `ORQ_LAUNCH_NON_INTERACTIVE=1` suppresses every prompt, including the login prompt.

Sandboxed execution is not available in this version.

### Per-agent environment overrides

| Variable | Purpose |
|---|---|
| `ORQ_GATEWAY_URL` | Gateway base URL for all agents except claude and gemini (OpenAI-shaped router) |
| `ORQ_ANTHROPIC_BASE_URL` | claude gateway base URL (Anthropic-native endpoint), honoured with default gateway routing |
| `ANTHROPIC_MODEL` | passes through to claude. With `--no-gateway`, a `provider/model_id` gateway ref triggers a warning because Anthropic will reject it |
| `ANTHROPIC_DEFAULT_OPUS_MODEL` / `_SONNET_` / `_HAIKU_` | optional. `orq launch claude` sets none of them: Claude Code resolves the `/model` tiers to current model ids itself. Export one with a bare id such as `claude-opus-5-5` to point a tier at a different model; a `provider/model_id` ref works only with gateway routing |
| `ENABLE_TOOL_SEARCH` | tool search with gateway routing, `true` by default. Set `false` to turn it off, or `auto` / `auto:N` to let claude decide |
| `CLAUDE_CODE_SIMPLE_SYSTEM_PROMPT` | Claude Code's full system prompt, with its safety and git rules, for every model, `0` by default on every claude launch. Set `1` for the short prompt on every model. Same order as the other variables here: a value in the `env` block of Claude's `settings.json` wins, then a non-empty value you exported, then the launch default. `orq connect claude` does not set it |
| `ORQ_CODEX_BASE_URL` / `CODEX_MODEL` | codex overrides |
| `ORQ_OPENCODE_BASE_URL` / `OPENCODE_MODEL` / `OPENCODE_MODELS` | opencode + kilo overrides |
| `ORQ_KIMI_BASE_URL` / `KIMI_MODEL` / `KIMI_MODELS` | kimi overrides |
| `ORQ_PI_BASE_URL` / `PI_MODEL` / `PI_MODELS` | pi overrides |
| `ORQ_OMP_BASE_URL` | omp override |
| `ORQ_COPILOT_BASE_URL` / `COPILOT_MODEL` | copilot overrides |
| `ORQ_GEMINI_BASE_URL` / `GEMINI_MODEL` | gemini overrides (Gemini-native endpoint) |

---

## orqi

[orqi](https://github.com/orq-ai/orqi) is the orq.ai assistant in your terminal: ask it to
investigate a failing agent, check workspace health or explain the platform, and it answers
using your workspace's own tools, models and skills.

```sh
orq orqi                                   # interactive session
orq orqi "why did my agent fail today?"    # one-shot
orq orqi --install                         # install or reinstall, then exit
```

The first run installs it, after asking, by running the orqi repo's own installer. It lands in
`~/.local/bin` (or `$ORQI_INSTALL_DIR`) and the session starts straight away, whether or not
that directory is on your PATH yet. Under `--no-input` nothing is installed and the command
prints the one-liner instead. When orqi is already installed, `--install` reinstalls into that
binary's own directory rather than the default, so a copy from Homebrew or a source build is
updated in place instead of being shadowed by a second one.

orqi reads the login session this CLI maintains, so `orq auth login` is all the setup it needs.
orq's own global flags go in front of the command word, and orqi's go behind it:

```sh
orq --profile staging orqi "why did it fail?"   # --profile is orq's
orq orqi --version                              # --version is orqi's
```

That split is the whole rule. Nothing typed after `orqi` is read as one of orq's flags, so a
prompt opening with `--workspace` or `--verbose` reaches orqi as words rather than being eaten,
and any flag orqi grows later works without orq having to hear about it. The two exceptions are
`--help` and `--install`, which orq answers itself; a leading `--` ends orq's parsing explicitly,
so `orq orqi -- --install` sends `--install` to orqi.

`--no-input` refuses rather than installing, so a script that needs both does it in two calls:

```sh
orq orqi --install                          # unconditional, prompts nobody
orq --no-input orqi "summarise today"       # fails loudly if the first call did not run
```

orqi publishes macOS (arm64, x86_64) and Linux x86_64 builds; on anything else the command says
so and stops.

---

## Environment variables

| Variable | Purpose |
|---|---|
| `ORQ_API_KEY` | API key for headless/CI auth. Any active profile outranks it because the profile is the selected credential |
| `ORQ_PROFILE` | Default profile (same as `--profile`). A selected profile's API key and server both outrank ambient `ORQ_API_KEY` and `ORQ_SERVER` values |
| `ORQ_SERVER` | The orq host (same as `--server`). Used when no active profile supplies a server, and drives every command — auth (`auth login`, `whoami`, `workspace`), the generated API commands, and the URLs `orq setup` writes and `orq launch` injects: router, anthropic and MCP |
| `ORQ_API_BASE_URL` | Deprecated spelling of `ORQ_SERVER`, honored for one release. The matching `--api-base-url` flag on `auth`, `workspace` and `doctor` is deprecated the same way |
| `ORQ_V1_BASE_URL` | Override v1 API base URL (advanced/local dev) |
| `ORQ_PROFILE_BASE_URL` | Override profile endpoint (advanced/local dev) |
| `ORQ_CLI_VERSION` | Version to install via `install.sh` |
| `ORQ_CLI_CHANNEL` | Release line for `install.sh`: `stable` (default) or `rc` |
| `ORQ_CLI_INSTALL_DIR` | Install directory for `install.sh` |
| `ORQ_CLI_QUIET` | Set to `1` to run `install.sh` without its banner, info block, progress bar and next-steps epilogue. Its `!` warnings and errors still print. What `orq update` uses |
| `ORQ_WEB_BASE_URL` | Web app base URL used for the links `orq setup` prints |
| `ORQ_NO_SPLASH` | Suppress the `orq setup` banner |
| `ORQ_NO_UPDATE_CHECK` | Suppress the update notice and the version check behind it |

`.env` and `.env.local` files in the current directory are loaded automatically.

### Versions

`orq version` prints the CLI version, the orq API version the build was
generated against, and the install method it was installed through; `-o json`
gives `cli`, `api_version` and `install_method`. `orq --version` remains the
compact CLI-version line used by installers and scripts.

The CLI's version is its own — it does not track the orq API version, which is
why the API line has to be reported rather than read off the tag. `--channel rc`
installs the pre-release line, built from the staging API schema.

### Updating

`orq update` replaces this binary with the latest published release through the
install method it was installed with: an npm install runs `npm install -g
@orq-ai/cli@<version>`, an `install.sh` install re-runs the installer pinned to
that same version, which verifies the release checksum and swaps the binary in
atomically. An rc build follows the rc line rather than being moved onto the
older stable release. A binary that
arrived some other way is refused rather than overwritten, with both commands
printed so you can pick. `orq update --check` reports the versions and changes
nothing.

Both versions are named on stderr before the install starts (`Updating orq
8.0.0 -> 8.5.2 (npm)`), and the child is kept quiet. npm's output is captured
and printed only if npm fails, so a successful update loses `changed 2 packages
in 2s` and a failed one still shows npm's own diagnosis. install.sh runs with
`ORQ_CLI_QUIET=1`, without the banner, the info block, the progress bar and the
next-steps epilogue it prints for a first install; its `!` warnings and errors
still come through as they happen.

At most once a day, after a command finishes, the CLI also checks the npm
dist-tag for its release line and caches the answer. When a newer version
exists, later runs print a single stderr line before the command's output,
telling you to run `orq update` — at most three times per 24 hours, so the
notice stays a nudge rather than a fixture of every command. The only request
is a `GET` of the public `registry.npmjs.org` dist-tags document: no version,
platform or identifier is sent anywhere. Nothing is printed when `ORQ_NO_UPDATE_CHECK` or
`CI` is set, when output is piped, when `-o` requested a machine
format, or when the check fails.

---

## Self-hosted orq.ai

```sh
orq auth login --server https://orq.acme.internal
```

The server selects the login session. There is one name for it, the global
`--server` (env: `ORQ_SERVER`), and you only pass it when you want to divert a
call. No per-command flag. Persist a host with `orq server set` when you do not
want to pass it on subsequent calls. The full order, highest first: `--server`,
the active profile's server, `ORQ_SERVER`, a host persisted globally with
`orq server set`, then `https://my.orq.ai`. `orq doctor` reports which of those
the current run used.
Switch back and forth between servers without logging out of either:

```sh
orq --server https://orq.acme.internal prompts list
orq --server https://my.orq.ai prompts list
```

That one host also drives everything `orq setup` writes and `orq launch` injects, so a coding agent on a self-hosted deployment never talks to the public gateway. On `orq launch`, global flags go before the agent name — `orq launch --server <url> claude`, or `orq --server <url> launch claude` — because everything after the agent name is handed to the agent verbatim, so its own flags (`--resume`, codex's `-p`) reach it untouched.

| Derived from `--server` | Used by |
|---|---|
| `<host>/v3/router` | model calls for codex, opencode, kilo, kimi, pi, omp, copilot |
| `<host>/v3/anthropic` | model calls for claude (Anthropic-native API) |
| `<host>/v3/google` | model calls for gemini (Gemini-native API) |
| `<host>/v2/mcp` | the orq MCP server, wired per session by `orq launch` and persistently by `orq connect mcp` |

```sh
orq auth login --server https://orq.acme.internal
orq --server https://orq.acme.internal setup
orq launch --server https://orq.acme.internal kimi
```

Nothing is compiled in: the same released binary serves SaaS, staging and every self-hosted deployment. `https://my.orq.ai` — the API spec's own `servers[0]` — is only the fallback when there is no server override.

For an exported API key in CI, set `ORQ_SERVER` (or pass `--server`) to target a
different host; a saved API-key profile carries its own server. Either source
resolves the same three URLs.

If a deployment serves the AI gateway from a different hostname than the platform API, override just that one with `ORQ_GATEWAY_URL` (all agents) or `--base-url` (one command) — see [per-agent environment overrides](#per-agent-environment-overrides). Both take precedence over the derived value.

---

## Development

### Project layout

```
cmd/orq/main.go              entrypoint
cli/generated/               bartolo-generated OpenAPI commands (DO NOT edit)
cli/custom/
├── register.go              custom entrypoint: middleware + commands
├── auth/                    OAuth device-login client, session store, URL resolution, projects/api-keys
└── commands/                cobra commands: auth, workspace, doctor, identity, setup, agents
npm/
├── cli/                     @orq-ai/cli wrapper (JS shim + optionalDependencies)
└── cli-<os>-<arch>/         per-platform binary containers
scripts/
├── build.sh                 local dev build
├── install-local.sh         install to ~/.local/bin
└── release-build.sh         cross-compile all platforms + stamp version
install.sh                    curl | sh installer
.github/workflows/release.yml CI release workflow
```

### Common commands

```sh
make build              # local dev binary at ./bin/orq
make install-local      # install to ~/.local/bin/orq
make completions        # generate shell completions into ./completions/
make tidy               # go mod tidy
make doctor             # run the doctor command
```

### Contributing

PR titles must be conventional commits (`feat:`, `fix(auth):`, `chore!:`) — CI
fails otherwise, and the type decides which release-notes section the PR lands
in. See [AGENTS.md](AGENTS.md) for the type → label table and the rest of the
repo conventions.

### Regenerating from OpenAPI

```sh
bartolo sync
```

This wipes `cli/generated/` and rebuilds it from `openapi.yaml`. **`cli/custom/` is never touched** — bartolo detects the existing directory and skips the stub.

### Cutting a release

You do not cut one by hand. `.github/workflows/release.yml` fires on every push
to `main`, releases when something that reaches a binary is unreleased —
`cli/custom/`, `cmd/orq/` (or `packages/orq-rc/cmd/` for the rc line), `npm/`,
`scripts/`, `install.sh`, `VERSION`, `go.mod`, `go.sum`, or either module's
`openapi.yaml`/`.bartolo.json`, changed since that line's last tag — and calls
`release-pipeline.yml`, which:

1. Resolves the version, by the rules in [docs/versioning.md](docs/versioning.md),
   and takes the next free tag from it. Nobody tags by hand. An rc release
   becomes `<next-minor>.0-rc.<n>`.
2. Regenerates `cli/generated/` from the module's schema.
3. Commits the regenerated tree and the resolved `VERSION` back to `main`
   (signed, through the Git Data API — `main` requires verified signatures), then creates and pushes the release tag before
   building. This makes the version record and its tag one release identity; a
   tag may briefly have no assets.
4. Cross-compiles 5 platform binaries (`darwin-arm64`, `darwin-x64`,
   `linux-x64`, `linux-arm64`, `win32-x64`), ad-hoc signs the macOS ones, and
   stamps version and `orqApiVersion` into all 6 `package.json` files.
5. Creates an idempotent draft GitHub release whose notes are the
   `## Release notes` sections of the PRs since the line's last tag, above
   GitHub's generated PR list. Uploads the raw binaries, their `.sha256` files, the man pages and a stamped `install.sh`, then publishes it.
6. Calls `publish-npm.yml`, which publishes the packages under `latest`
   (stable) or `rc` (pre-release), skipping package versions already present so
   a retry can resume. It is called rather than triggered by the release event,
   because GitHub does not start a workflow run from an event raised with
   `GITHUB_TOKEN`; its `workflow_dispatch` is the manual retry. The npm
   dist-tags are what `install.sh --channel rc` resolves a version from.

`.github/workflows/**` is deliberately not a release trigger: a change to the
pipeline itself ships with the next release that has something to ship.

npm publishing authenticates through OIDC (`id-token: write`), not a stored
token. `workflow_dispatch` runs a release on demand — `stable`, `prerelease` or
`both` — and no longer collides with an existing tag, because the patch is
resolved rather than read.

The orq API version comes from `.bartolo.json`'s `app_version`, which
orquesta-web writes when it publishes a schema. It is recorded in the release
and in the binary; it is not the CLI's version.

To reproduce the release build locally (without publishing):

```sh
./scripts/release-build.sh 0.1.0
ls npm/cli-*/bin/
```

---

## License

MIT — see [LICENSE](./LICENSE).
