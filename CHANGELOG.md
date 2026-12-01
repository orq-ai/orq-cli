# Changelog

All notable, user-visible changes to the `orq` CLI belong here: new commands,
removed or renamed commands and flags, output-format changes, and behavior
changes scripts could observe. Internal refactors do not.

## Stability contract

What you may depend on, and what you may not:

- **`-o json` output on stdout is the machine contract.** For commands backed
  directly by an orq API endpoint, field names and structure follow that
  endpoint's response. Documented transformation commands may instead expose
  their own documented derived schema; for example, `orq traces conversation`
  returns a canonical normalized conversation. Scripts should parse `-o json` and
  nothing else. Caveat on what CI enforces: the
  `surface.json` gate below covers command paths and flags only, not response
  field shapes. A renamed or dropped API response field flows through
  regeneration into `-o json` with nothing in CI failing, so response
  field-shape changes are announced here by hand, not caught automatically.
  Fingerprinting response types per command so the gate covers them too is
  tracked in RES-1133.
- **TOON (the default terminal format) is presentation-only.** It exists for
  human readability and may change rendering between releases without notice.
  The `toon-go` dependency is pinned in `go.mod` and a golden-output test
  (`cli/custom/toon_golden_test.go`) makes any rendering change a deliberate,
  reviewed event rather than a silent one, but it is still not a contract.
- **Exit codes:** `0` success, `2` a bad invocation (a usage error: a bad flag
  or value, an unknown command or subcommand, or a destructive command refused
  without `--force` in a non-interactive shell), `1` any other failure, `130`
  interrupted (SIGINT), `143` terminated (SIGTERM). A destructive prompt the
  user declines in a terminal exits `0` (it is a choice, not a failure). Two exceptions: `orq launch` and `orq orqi` run
  another program and propagate that program's exit status verbatim, so any
  value from `2` to `255` can come back — `127` when the child binary does not
  start, `128+signum` when it is killed by a signal (`137` for SIGKILL), and
  otherwise whatever the child itself returned. Scripts wrapping `orq launch`
  or `orq orqi` should treat any non-zero code as failure rather than matching
  on the codes above.
- **Errors go to stderr; results go to stdout.**
- **The command surface is tracked in `surface.json`.** CI fails any change to
  commands or flags that is not consciously committed, so the surface cannot
  drift silently under an OpenAPI regeneration. Removing or renaming a command
  or flag is announced here at least one release before it disappears, and the
  old spelling keeps working, hidden and warning, until then. That notice is
  what costs users their attention, so the removal that follows it is a minor.
  A command or flag that disappears without one is the breaking case, and it is
  what cuts a major.

## Versioning

The CLI has its own semver, independent of the orq API line (RES-1434). The line
starts at `5.0.0`: everything at `4.12.x`–`4.15.0-rc.x` was the orq API's number
rather than the CLI's, and starting above all of it means no release this line
ever cuts can collide with a version npm has already published.

The tag `v<version>` is the authority — the release pipeline creates it, and
writes the same number back to `VERSION` at the repo root so a checkout knows
what it last shipped. You never tag by hand, and hand edits to `VERSION` are for
one case only (below). A pre-release build of the next release is published on
the `rc` line, under that release's own number: an rc previewing `5.2.0` is
`5.2.0-rc.N`, and an rc previewing a patch is `5.1.4-rc.N`. The rc line carries
its own orq API schema, so its bump is resolved from that schema and can be
larger than the stable line's on the same commit.

### What moves the version

Every release takes the larger of two answers:

- **What the orq API did** — the CLI moves the same field the orq API version
  moved: their major is our major, their minor our minor, their patch our patch.
  The API is the contract these commands are generated from, so the size of
  their change is the size of ours. A schema republished at the same
  `app_version` contributes nothing above a patch.
- **What our own commits did** — read from their conventional-commit types since
  the last release: a `!` or a `BREAKING CHANGE:` footer earns a major, `feat:` a
  minor, everything else a patch. The type table is in `CLAUDE.md`, next to the
  commit rules, so it is read while the commit is being written.

So an orq patch release carrying a `feat:` of ours is a minor, and a `fix:` on
its own is a patch.

`VERSION` is the record of what was last released on this line — the pipeline
writes it on every release — and the bump is applied to it exactly once, rather
than to whatever the highest tag happens to be. Applying it to a tag range the
bump was itself derived from is what would count the same commits twice.

A `VERSION` with no tag of its own means the line has not started yet — that is
how `5.0.0` is published as `5.0.0` and not as `5.0.1` — or that someone is
forcing a number the rules would not reach on their own. That hand edit is the
one case for touching the file. The pipeline takes the next free tag from what
you write, so it is a floor rather than a promise — and it refuses to release at
all when what it resolves would sort below a version already published, which is
what a stale or mis-merged `VERSION` looks like.

### Release notes

The `## Unreleased` section below is the release notes. At release time the
pipeline renames it to the version being cut, opens a fresh empty one, commits
that back to `main`, and puts the section at the top of the GitHub release —
above the generated commit list, under the orq API line. An empty section is
left alone, and that release carries the generated list alone.

That is the whole reason entries are written per PR: nobody writes release notes
at release time, so they have to already exist.

The orq API version a build was generated against is recorded, not encoded:

- `orq --version` prints it under the CLI version, and `orq version` reports
  both plus the install method (`-o json` for scripts).
- Every GitHub release's notes open with **Built against orq API <version>**.
- `orq doctor` carries it as `binary.api_version` in the structured report
  (`-o json`) and in the `--report` bug-report body.
- `npm view @orq-ai/cli orqApiVersion` reads it off the published package.

A release is now cut for any change that reaches a binary, including
hand-written CLI code and `install.sh` — not only for an API schema bump, which
used to be the sole trigger and left CLI fixes unreleased until an unrelated
API version happened to land. The `surface.json` gate plus this file remain the
controls on surface changes, whichever side they originate from.

## Unreleased

## [12.16.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.16.0) — 2026-12-01

- **Added:** `orq connect claude gateway` routes Claude Code through the orq AI
  Gateway persistently (RES-1988). It writes the variables `orq launch claude`
  sets for one session into the `env` block of `~/.claude/settings.json` (or
  `$CLAUDE_CONFIG_DIR/settings.json`). With `--subscription`, Claude keeps its
  own login and its subscription pays for `anthropic/` models, and the orq key
  goes in an `x-orq-api-key` header. Without it, the API key's workspace pays.
  The values it replaces are recorded in `settings.json.orq-gateway.json`, and
  `orq disconnect claude gateway` restores them. `--status`, `doctor` and
  `-o json` report the wiring. Claude's gateway is opt-in: a bare or `--yes`
  run never wires it, only one that names Claude and asks for the gateway does.
- **Added:** `orq connect` takes a flag pair per capability: `--gateway`,
  `--otel`, `--skills`, `--mcp`, and `--no-gateway`, `--no-otel`, `--no-skills`,
  `--no-mcp`. Named capabilities are the whole set. With none named, every
  capability is, minus the `--no-` ones. For example:
  `orq connect claude --gateway --subscription --no-otel --mcp`.
  `--subscription` now implies the gateway.
- **Changed:** an interactive `orq connect` that names no capability shows a
  menu of the capabilities the selected agents can receive, instead of wiring
  all of them. When the gateway is ticked for claude or codex, it also asks
  whether the workspace or your own subscription pays. When Claude Code is
  picked alongside other agents, the ticked gateway does not cover it: Claude
  gets its own question, which defaults to no. `--yes`, `--no-input`,
  `--dry-run`, `-o json` and any named capability skip the menu, so scripts are
  unaffected. `orq setup` uses the same menu.
- **Changed:** `orq launch claude` warns when a gateway route that
  `orq connect` wrote into Claude's `settings.json` overrides its own choice.
  Claude applies that file over the environment launch passes in, so
  `--no-gateway` or a different billing mode would otherwise do nothing, silently.

## [12.15.3](https://github.com/orq-ai/orq-cli/releases/tag/v12.15.3) — 2026-12-01

- **Changed:** the embedded orq skills move to assistant-plugins v5.3.0 (was v5.0.0), with orq-trace 0.6.1. Added: `orq-build-benchmark`, `orq-grade-skill`, `orq-trace-format`.

## [12.15.1](https://github.com/orq-ai/orq-cli/releases/tag/v12.15.1) — 2026-12-01

- **Fixed:** `orq sessions list` and `orq sessions get-count` no longer fail
  with `filters: value is required` when run without `--filters`. They now
  send an empty filter, which matches every thread. A body piped in or read
  with `--from-file` is sent as given.
- **Changed:** `orq sessions --help` now says the group is trace threads and
  points to `orq auth sessions` for the logins saved on this machine.

## [12.15.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.15.0) — 2026-12-01

- **Changed:** `orq traces create` is now `orq traces annotate` and
  `orq traces delete` is now `orq traces remove-annotation` (RES-1949). Both
  act on span annotations, not on traces. Arguments and flags are unchanged.
- **Deprecated:** `orq traces create` and `orq traces delete`. They still run
  for one release, are hidden from help, and print a deprecation warning on
  stderr.

## [12.14.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.14.0) — 2026-11-24

- **Added:** `orq setup` and `orq connect` now wire Cursor (RES-1808).
  `orq connect cursor` writes the orq MCP server into `~/.cursor/mcp.json`, or
  `.cursor/mcp.json` with `--local`, as a URL and nothing else, and installs the
  skills into the shared `.agents/skills` directory, which Cursor reads.
  `orq connect --status` and `orq disconnect` cover it too. Gateway routing is
  not wired for Cursor: it receives `mcp` and `skills` only. The skills directory
  is shared, so a bare `orq disconnect cursor` removes the skills for every agent
  that reads it; `orq disconnect cursor mcp` drops only the MCP entry. The
  command names the other detected agents that share the directory, with
  `--dry-run` too. `orq connect cursor mcp` warns when it replaces an
  `orq-workspace` entry that was already there, and says so when it refuses a
  `mcp.json` because of comments or trailing commas.

## [12.12.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.12.0) — 2026-11-23

**Changed:** profile API keys move to the OS keychain (macOS Keychain, or Linux
Secret Service through `secret-tool`) on first use; elsewhere, or with no
Secret Service, the key stays in the 0600 `credentials.json`. `credentials.json`
keeps an `api_key_store` marker in place of the key. `ORQ_CREDENTIAL_STORE=file`
now also keeps new profile keys in `credentials.json`, as it already did for
sessions; it does not move keys already in the keychain back. A key in a store
this process cannot read is reported as unreadable, with the store named and the
fix (unlock the store, or unset `ORQ_CREDENTIAL_STORE`), rather than as a
missing key. This covers `orq connect` and `--project` as well. `orq setup` and
`orq auth login --api-key` say where the key was saved.

**Added:** `orq doctor -o json` reports `auth.api_key_store` and, when the store
cannot be read, `auth.store_error`. It adds an `api_key_store` check and the
`auth.status` value `profile-store-unreadable`. `orq status -o json` adds
`api_key_store` and `store_error`, and `orq status` exits non-zero in both
output modes when the store cannot be read. `orq auth profile list` shows
`in <store>` in the KEY column for a stored key.

**Downgrade caution:** an older `orq` sees a profile whose key is only in the
store as keyless, and its layout migration can delete that profile. Do not run
an older `orq` against a `credentials.json` written by this version.

## [12.11.8](https://github.com/orq-ai/orq-cli/releases/tag/v12.11.8) — 2026-11-23

- **Fixed:** `orq launch claude` pinned the `/model` tiers to model ids that went
  stale with every new Anthropic tier, so each one needed a CLI release
  (RES-1840). It no longer exports `ANTHROPIC_DEFAULT_OPUS_MODEL`,
  `_SONNET_MODEL` or `_HAIKU_MODEL`: Claude Code resolves `opus`, `sonnet` and
  `haiku` to current model ids itself, and the gateway serves them. Checked with
  Claude Code 2.1.330. An older Claude Code resolves the tiers to older models
  without an error (2.1.281 sends haiku as `claude-haiku-4-5-20251001` and sonnet as
  `claude-sonnet-5`); update it, or export the tier variable with a bare id such as `claude-opus-5-5` to pin a model.
  A value you exported for any of the three still reaches
  the session, but `--dry-run` no longer lists it.

## [12.11.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.11.0) — 2026-11-18

- **Changed:** `orq launch claude` now matches a first-party Claude Code session
  more closely (RES-1758). It turns tool search back on through the gateway
  (`ENABLE_TOOL_SEARCH=true`), which the gateway host otherwise disables; this
  cuts the first-turn prompt by roughly a third, more with MCP servers loaded. It
  also pins the current model tiers (`claude-opus-5-5`, `claude-sonnet-5-5`,
  `claude-haiku-5-5`) instead of the stale ones, so model, max tokens, effort and
  the per-turn-control beta line up with first party. A value you exported for
  `ENABLE_TOOL_SEARCH` or any `ANTHROPIC_DEFAULT_*_MODEL` still wins, and
  `--dry-run` shows them.

## [12.10.3](https://github.com/orq-ai/orq-cli/releases/tag/v12.10.3) — 2026-11-18

**Changed:** `orq mcp`, hidden in 12.10.2, now sits under Utilities in help. It runs a local MCP server that offers the orq.ai API as tools (`orq mcp --help`).

## [12.10.2](https://github.com/orq-ai/orq-cli/releases/tag/v12.10.2) — 2026-11-18

**Fixed:** API-key profiles saved by earlier versions authenticate again. 12.10.1 rejected them with `profile declares auth type "apikey"; this CLI registers ApiKey`; profiles 12.10.1 saved keep working too. `orq auth profile add <name>` is one command again, with no `ApiKey` subcommand. The `orq mcp` server that 12.10.1 added by accident is hidden from help.

## [12.10.1](https://github.com/orq-ai/orq-cli/releases/tag/v12.10.1) — 2026-11-18

**Changed:** the embedded orq skills move to assistant-plugins v5.0.0 (was v4.0.0), with orq-trace 0.6.1. Added: `orq-create-skill`. Removed: `create-skill`. An existing install drops the removed skills on its next refresh; `orq connect skills` installs the added ones.

## [12.10.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.10.0) — 2026-11-18

**Changed:** `orq connect <agent> otel` (today: `claude`) now needs a durable
API key. When none is saved, or the only one is the login session's hour-long
token, it offers to log in and create one, the same prompt `orq connect` uses
for the gateway. Without a key it writes nothing and says so, instead of saving
an exporter that cannot authenticate. Runs with `--yes` or `--no-input` never
create a key. Every connect leg now picks its key from one place, in one order:
`--api-key`, the saved key, `ORQ_API_KEY`, then an `orq auth login --api-key`
login; that last one is now reused instead of minting a second key.

**Added:** for quick checks, `orq connect <agent> otel` can write the login
token instead of a durable key: pick "Use my login token" at the key prompt, or
pass `--use-login-token` (the only way in `--yes`/`--no-input` runs; it needs `orq auth login` and no profile). `orq setup` does not offer it. It warns
that traces stop when the token expires, in about an hour, and the next connect
run with a durable key replaces it. The gateway still needs a durable key, so
it is skipped when the login token is picked.

**Changed:** `orq launch` offers the same key when it would hand the agent (and
its trace export) the session token, with three choices: create the
key, use the login token this time, or use it and stop asking in this
directory. `orq setup` creates the key whenever you want it.

## [12.9.9](https://github.com/orq-ai/orq-cli/releases/tag/v12.9.9) — 2026-11-17

**Fixed:** `orq projects use`, `orq switch`, `orq setup` and `orq auth login` no
longer overwrite what another `orq` command saved to the session while they were
waiting on the network, such as a gateway key from a parallel `orq setup`.

**Changed:** if your login is replaced or removed while `orq projects use`,
`orq switch` or `orq setup` is running, the command now fails with "the login
changed while this command ran" and saves nothing. Before, it wrote the old
login's session back over the new one.

## [12.9.2](https://github.com/orq-ai/orq-cli/releases/tag/v12.9.2) — 2026-11-12

**Changed:** `orq setup` and `orq connect skills` install the current orq
skills, from [assistant-plugins](https://github.com/orq-ai/assistant-plugins)
4.0.0; until now the CLI shipped a copy from 2026-07-29. The set grows from 14
to 20 skills: `orq-analyze-trace-failures` and `orq-optimize-prompt` are
replaced by `orq-analyze-traces` and `orq-improve-agent`, and `create-skill`,
`orq-cli`, `orq-quickstart`, `orq-recommend-evaluators`, `orq-review-agent` and
`orq-shared` are new. An existing install drops the two retired skills on its
next skills command; run `orq connect skills` again to install the new ones.
From now on a scheduled workflow opens a PR whenever assistant-plugins
releases, so the embedded skills no longer go stale between CLI releases.

**Changed:** `orq launch claude --trace` loads orq-trace 0.6.1 (was 0.5.0) and
pins its destination with `ORQ_OTLP_ENDPOINT`, which 0.6 reads in place of a
config file, so a traced staging session keeps exporting to staging.

## [12.9.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.9.0) — 2026-11-10

**Added:** `orq launch` can authenticate the orq MCP server in a run with no
browser. `--mcp-auth env` (claude, codex, opencode, kilo, gemini) makes the
session's entry name `ORQ_API_KEY`; the key itself is still never written. The
default stays `oauth`. This reverses two earlier decisions, both only under this
flag: "launch writes no credential" now means no credential value, and a session
entry takes precedence over a persisted one, which may never have finished its
browser login. Tools need a workspace API key with their permissions, since the
key `orq setup` saves holds only gateway access and model read. Tool approval
stays with the agent, so a headless codex or gemini run also approves each tool.
An `ORQ_MCP_URL` whose scheme, host or port differs from the API base is
refused under this flag, because the credential would go there. The flag never offers a browser
login, so log in first or export a key.

**Added:** `orq launch --thread-id <id>` and `--metadata <key=value>` (same
agents) send `X-ORQ-THREAD-ID` and `X-ORQ-METADATA-<key>` on the agent's model
calls, so a caller can find or tag one run. Values and keys the gateway would
drop, truncate or read for itself are refused at parse time, and so is a thread
id over 256 characters. A claude launch with these flags while a provider switch
such as `CLAUDE_CODE_USE_BEDROCK` is on fails before claude starts, because that
provider never sees the headers. `--mcp-auth`,
`--thread-id` and `--metadata` are now launcher flags on every agent, so an agent's
own flag of that name goes after `--`.

**Changed:** a gemini launch with no thread id now sends a generated
`X-ORQ-THREAD-ID` and prints it on stderr, because gemini-cli sends no session id
and each of its model calls was otherwise a separate trace. An id you export in
`GEMINI_CLI_CUSTOM_HEADERS` or pass with `--thread-id` is used instead.

## [12.4.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.4.0) — 2026-10-22

**Added:** `orq auth token` prints the access token of your browser login for
the active workspace and project (or the ones `--workspace` / `--project`
name), exchanging a fresh one first when the cached token is expired or about
to expire. `--refresh` exchanges a new one regardless, for a caller the API
answered with `authz_stale`. The bare output is the token alone, for
`$(orq auth token)`, whatever `ORQ_OUTPUT_FORMAT` says; a typed `-o json`
returns `{token, expires_at, workspace, project_id, server}`. It gives tools
that reuse an `orq auth login` (orqi among them) a supported way to get the
token without reading `~/.orq/sessions/<host>.json`, whose secrets are now
kept in the OS credential store. API keys are never printed.

**Changed:** the tokens of an `orq auth login` (refresh, bootstrap and
workspace access tokens, and the gateway key) are kept in the macOS Keychain or
the Linux Secret Service (`secret-tool`) instead of
`~/.orq/sessions/<host>.json` (RES-1682). The file keeps the non-secret state,
its token fields are empty, and a new `secretStore` field names the store. An
existing login moves on the first command, with a one-line notice on stderr.
The file is not an interface: a tool that read tokens out of it should run
`orq auth token`. Windows, and Linux without a reachable Secret Service, keep
the tokens in the file as before.

**Added:** `ORQ_CREDENTIAL_STORE=file` keeps the tokens in the session file on
any platform (CI, containers). A login whose tokens are already in a store
needs one `orq auth login` in that mode; orq says so rather than reporting a
missing token. `orq doctor` has a `credential_store` row naming where the
tokens are, in every session state, and warns about any session or
`.deprecated` file still holding them in plaintext. `orq auth sessions` lists a
login whose store this process cannot reach as `unreadable`.

## [12.3.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.3.0) — 2026-10-22

**Changed:** the updated TOON renderer prints empty arrays as `[]` and leaves
alphanumeric IDs such as `01ABC234DEF567GH` unquoted. JSON output is unchanged.

**Added:** `orq auth sessions --check` (RES-1692) refreshes saved logins whose
bootstrap token has expired. Each row reports `ok`, `needs-refresh`, `signed-out`,
`invalid`, or `unreadable`. Unexpired logins use local state; an inconclusive
refresh leaves an expired login as `needs-refresh` rather than marking it dead.

**Fixed:** server-rejected refreshes are recorded as `signed-out` (RES-1692),
including revoked refresh tokens and deactivated accounts. A fresh login clears
the mark. `orq doctor` exits non-zero for any non-transient failing check,
including a dead login or invalid credential. Timeouts, refused connections, and
HTTP 5xx still appear as failing rows but do not fail the command; configuration
errors such as DNS or TLS failures do. Server validation rejects a saved gateway
key only on HTTP 401; a project-scoped key's HTTP 403 does not prove it invalid. Launch
validates saved keys even when PreRun has injected a session token. Delayed
health responses preserve a newer login, logout, and concurrent session settings
instead of restoring an old session snapshot.

## [12.1.1](https://github.com/orq-ai/orq-cli/releases/tag/v12.1.1) — 2026-10-20

- **Changed:** API validation errors now print the field and reason the server
  returns (for example `owner: owner.type must be service_account`) instead of
  only the generic summary.

## [12.1.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.1.0) — 2026-10-19

**Added:** `orq traces get-batch [trace-id ...]` fetches many traces, or their
spans with `--spans`, in one process instead of running `orq traces get` once
per id. Ids come from arguments or stdin (one per line), so it pipes from `orq
traces search`. Output is a `-o json` array in input order, one `{id, trace}` /
`{id, spans}` / `{id, error}` entry per id; a failing id does not abort the rest.

## [12.0.1](https://github.com/orq-ai/orq-cli/releases/tag/v12.0.1) — 2026-10-19

**Fixed:** a bad invocation now exits `2` (a usage error), not `1`. Bad flags
and values, unknown commands and subcommands, and a destructive command run
without `--force` in a non-interactive shell were already reported as usage
errors but still exited `1`; they now exit `2`, so a script can tell a typo from
a failed request. Success stays `0`, other failures stay `1`, and a destructive
prompt the user declines exits `0`.

## [12.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v12.0.0) — 2026-10-18

- **Added:** the generated commands catch up with the orq API after five weeks
  without a stable schema: `orq decisions`, `orq websearch`, `orq hub`,
  `orq model-fusions`, `orq sessions`, `orq telemetry`, `orq views`,
  `orq file-systems` and `orq workspaces`,
  plus `orq feedback submit`, `orq datasets create-datapoints` (bulk) and
  `orq datasets delete-datapoints`. The root help gains a **Factory** section
  (`file-systems`).
- **Breaking: removed commands.** `orq documentation` and `orq finder` are
  private API and no longer in the public schema, and so are `orq model-sharing`
  and the `orq traces insights-service-*` commands (15 in all). There is no
  replacement for any of them.
- **Changed:** `orq classify` is hidden. It is deprecated in favour of
  `orq decisions` and still works if you call it.

## [11.6.0](https://github.com/orq-ai/orq-cli/releases/tag/v11.6.0) — 2026-10-18

- **Changed: `orq connect claude otel` configures native
  OpenTelemetry metrics and logs instead of installing trace hooks.** It writes
  Claude's user settings using the resolved server's `/v2/otel` endpoint and a
  configured durable API key when available. `--status` and `orq disconnect
  claude otel` now inspect and remove the native settings; existing hooks and
  plugins are preserved. To remove a trace plugin installed by an older CLI,
  run `claude plugin uninstall orq-trace@orq-claude-plugin`. Re-run `orq
  connect claude otel` to configure native telemetry. `orq launch claude
  --otel` continues to provide session tracing. Disconnect stops native export
  and retains recovery state if the collector endpoint or authorization header
  was edited, so it cannot restore a saved credential to a different server.
  Updating native settings also preserves unrelated JSON number precision.

- **Fixed: `orq setup --server <host>` now makes that host the default,** as
  `orq server set <host>` would. Setup signed in, minted the gateway key and
  wired agents against the typed host, but never saved it, so the next
  `orq launch` or `orq connect` without `--server` went back to the hosted
  service and missed that login. The host is saved only when setup completes.
  When a profile is in force, its existing server binding is also updated so
  profile precedence cannot route the next bare command to an older host. A
  host from `ORQ_SERVER` is not saved, since it already applies on every run
  that has it. The success screen explains that `orq server clear` clears the
  global default, while the active profile keeps its own server binding. This
  also applies to successful capability-only setup, and the saved-server notice
  remains visible under `--no-input`.
  `orq connect claude mcp` also uses the resolved server, so a persisted MCP
  entry no longer points at the hosted service when the configured default is
  self-hosted.

## [11.5.1](https://github.com/orq-ai/orq-cli/releases/tag/v11.5.1) — 2026-10-14

- **Added:** `orq launch omp` and `orq connect omp` support omp (oh-my-pi).
  Launch routes a session's model calls through the AI Router, wires the orq
  MCP server, and links orq's skills for that session only. Connect persists
  the same three: the `orq` provider in `~/.omp/agent/models.yml`, the orq MCP
  server in `~/.omp/agent/mcp.json`, and the skills links. A launched omp
  session normally keeps your providers, MCP servers, logins, settings,
  skills, extensions and sessions, without rewriting your existing config.
  Launch creates persistent login and session storage when missing, so the
  MCP login made once with `/mcp` and conversation history survive cleanup.
  If symlinks are unavailable, launch warns and uses an isolated orq-only
  session instead of aborting; user config and state are not carried over.
  Malformed user `.mcp.json` is ignored for the session and left untouched.
  Legacy `models.json` in the default omp directory is accepted and its other
  providers retained. Connect writes `models.yml` with private 0600
  permissions. When `OMP_PROFILE` or `PI_PROFILE` is set, launch warns,
  selects the default profile for the session, and suggests
  `orq connect omp` for persistent wiring.
  Override the gateway URL with `ORQ_OMP_BASE_URL`.

- **Fixed: `orq setup` no longer warns "could not confirm the key's workspace"
  for a project-scoped key,** whether it was just minted or reused from an
  earlier run. Such a key can't read workspace settings, and setup already
  recorded its workspace when it minted the key. Keys passed with `--api-key`,
  or saved for a different workspace, still warn.
- **Fixed: `orq launch` no longer links a skill the agent already loads, with
  identical content, from another directory.** Launched from a project, it used to link every orq skill
  into the project's `.agents/skills` (or `.claude/skills`) even when the same
  skill was in `~/.agents/skills` or a parent directory up to the repository
  root. Pi then reported a name collision for each one at startup. Launch now
  skips a skill whose copy elsewhere matches the bundled one file for file, and
  does not create the project skills directory when nothing is left to link. A
  copy that differs is still linked, so the session runs the bundled version,
  and launch prints a warning naming how many differ and where. The warning
  suggests `orq update` only when a newer CLI release is out (checked against
  the update cache, fetched if stale), and drops the suggestion when this CLI
  is already the latest.

## [11.4.0](https://github.com/orq-ai/orq-cli/releases/tag/v11.4.0) — 2026-10-06

- **Changed: the command is `orq traces conversation` again,** with the short
  alias `orq traces conv`, so the CLI matches the orq docs. Every flag
  (including `-x`/`--exclude` and `--tool-max-chars`) and the `-o json` schema
  are unchanged. The `xml` render frames the turns in `<conversation>` rather
  than `<thread>`. That render is the human reading view, not the machine
  contract above; anything matching the tag should read `-o json` instead.
- **Deprecated:** `orq traces thread`. It still works for one release, hidden
  from help, with the same flags and the same stdout as `orq traces
  conversation`, and prints a deprecation warning on stderr naming the new
  spelling; `-o json` output is untouched. It will be removed in a later
  release: scripts should switch to `orq traces conversation` (or `conv`).

## [11.3.0](https://github.com/orq-ai/orq-cli/releases/tag/v11.3.0) — 2026-10-02

- **Changed:** human output (TOON and tables) shows Unix-epoch timestamps as
  UTC RFC 3339, e.g. `2026-05-04T00:00:00Z` instead of `1777852800`. This
  covers `created` and `deprecation` in `orq model-catalog`, `created` in
  `orq models list`, `created_at` and `completed_at` in `orq responses`, and
  `created` in chat, completions and images responses. `-o json` and `-o yaml`
  still print the API's value.
- **Changed:** human output shows `context_window` as a compact token count:
  the raw number below 1000, whole thousands below a million (`262144` shows
  as `262K`), and millions with one decimal above (`1.5M`). `-o json` and
  `-o yaml` still print the API's value.

## [11.1.1](https://github.com/orq-ai/orq-cli/releases/tag/v11.1.1) — 2026-10-01

- **Fixed:** `orq auth login --api-key` now keeps an unselected API key in the
  host-keyed login store, so later commands can use it without an environment
  variable. It wins over an older browser session; a later browser login
  switches back. `--profile x --api-key` still saves to profile `x`, and a
  selected profile or user-supplied environment key takes precedence.
  `orq status` reports the credential in use, and
  `orq auth logout` clears the stored login. A successful `orq setup --api-key`
  also persists the key when no profile is selected; a failed setup keeps the
  previous login. Login JSON keeps its `profile`
  field, empty when none was selected.

## [11.1.0](https://github.com/orq-ai/orq-cli/releases/tag/v11.1.0) — 2026-10-01

- **Changed: `orq launch claude` routes through the AI Router by default
  without forcing a model.** Usage bills to the named orq workspace. Pass
  `--no-gateway` to use Claude Code's own Anthropic login
  for model calls; `--gateway` explicitly selects the default. `--model`
  still sets `ANTHROPIC_MODEL`, and nothing else does.
- **Added: `orq launch claude` captures the session as an orq trace**, in the
  same way it wires MCP and skills: on unless you decline it. It turns on
  Claude Code's metrics and logs export and loads the bundled `orq-trace`
  plugin for that session only, without installing anything into your claude
  config. The hooks need `node` on PATH. `--no-otel` leaves the session
  uncaptured, and `--otel` names the default explicitly.
- **Fixed: the bundled `orq-trace` plugin redacts provider keys in tool text
  and keeps queued traces with their original workspace.** Segmented keys,
  bare JWTs and bearer tokens could otherwise reach a trace in plaintext;
  after a send failure, a later session could replay the queue under another
  workspace's key. Batches now carry a destination fingerprint and are only
  retried there. Undeliverable batches produce a warning for each destination.
- **Added: `otel`, a fourth `orq connect` capability**, so the sessions you
  start yourself are traced too, not only the ones `orq launch` starts.
  `orq connect claude otel` installs the `orq-trace` plugin through Claude
  Code's own plugin manager, from the public `orq-claude-plugin` marketplace,
  and `orq disconnect claude otel` uninstalls it and leaves the marketplace for
  the other orq plugins. It writes no key: the plugin posts with the
  `ORQ_API_KEY` your shell exports, and the command says so when your shell
  exports none. Tracing is part of a bare `orq connect`, `orq setup` and
  `--status` like the other three, and `-o json` carries it under `otel`.
  Claude Code is the only agent with a plugin mechanism for it; the others
  report that rather than a wire.
- **Changed: gateway routing says when a provider switch in your shell defeats it.**
  `CLAUDE_CODE_USE_BEDROCK`, `CLAUDE_CODE_USE_VERTEX` and their siblings send
  Claude Code to that provider, where the gateway URL is not read at all. They
  stay in force, and launch warns that routing does nothing rather than
  claiming the session bills to the workspace. Bare Anthropic model IDs are
  accepted by the gateway, so launch no longer warns about a missing
  `provider/` prefix.
- **Changed: a bare `orq connect` now installs a plugin that traces
  every later Claude Code session.** Naming no capability has always meant all
  of them, and `otel` is now one of them, so `orq connect claude` writes the
  `orq-trace` plugin into your claude config rather than into one session. It
  keeps tracing sessions you start yourself, with no orq command involved,
  until you run `orq disconnect claude otel`. To wire the rest and leave
  tracing out, name what you want: `orq connect claude mcp skills`. A session
  can still decline it one at a time with `orq launch claude --no-otel`, which
  now also switches off an installed plugin for that session. That switch
  reaches orq-trace 0.5.0 and newer; against an older install the launch says
  so and warns that the session is still traced, rather than reporting a
  decline it cannot deliver.
- **Changed: the capability is spelled `otel`, not `tracing`.** The
  earlier spelling parsed and then refused itself with "not available yet", so
  `orq connect tracing` and `orq setup --capability tracing` are now errors that
  name the capability list. Nothing was ever wired under the old name.
- **Added: a Windows PowerShell installer script** that downloads and verifies
  the x64 CLI release, keeps the previous binary if an upgrade fails, and adds
  the install directory to the user PATH. New releases include the script;
  the `cli.orq.ai/install.ps1` endpoint is pending its separate hosting rollout.

## [11.0.2](https://github.com/orq-ai/orq-cli/releases/tag/v11.0.2) — 2026-09-29

- **Changed: API errors name the fix.** A failed request used to print
  `error calling operation: HTTP 403:` and the raw response body. It now prints
  the status, the API's own message, any per-field validation problems, its
  doc link (or the API reference when none was returned) and request id,
  followed by one line on what to do for 401, 403, 429 and 5xx. Long proxy
  responses are truncated. Only stderr text changed; exit codes are the same.

- **Changed: "you are not logged in" and the missing-key error say to run
  `orq auth login`.** The missing-key error used to point at `auth setup`,
  which no longer exists.

- **Changed: the profile-precedence warning** ("using the API key from profile
  ..., ignoring ORQ_API_KEY") says how to use the environment key instead, and
  is no longer printed by commands that send no request (`version`,
  `auth profile`, `auth sessions`, `server`, `default-format`, `update`,
  `completion`, `disconnect`, `connect --status` and the help commands).

- **Added: "did you mean" inside a command group.** `orq agents get x` used to
  print the whole `agents` help page and exit 0. It now fails (exit 1) with the
  unknown name and suggests `retrieve`, and a typo such as `orq agents lst`
  suggests `list`. `orq agents` and `orq agents help` still show the help.

- **Changed: `orq doctor`'s `mcp` row** is one line naming every agent without
  an MCP entry and one `orq connect <agents> mcp` command, instead of one
  message per agent joined together; the `-o json` message text changed with
  it (its `details` did not). `orq connect --status` names the command that
  wires the agents it lists as unwired, keeping any capabilities you asked
  about.

## [11.0.1](https://github.com/orq-ai/orq-cli/releases/tag/v11.0.1) — 2026-09-28

- **Fixed: a login session no longer gets stuck on `401 authz_stale`.** The
  platform invalidates workspace tokens when the workspace's project, team or
  membership setup changes, well before the token expires. The CLI kept
  sending the cached token until it expired, so every command after
  `orq projects create` failed for up to 30
  minutes. A request that gets `authz_stale` now fetches a fresh token and is
  retried once. Concurrent refreshes for different workspace/project slots
  preserve both replacements. An explicit API key (`ORQ_API_KEY` you set
  yourself, or a credentials profile) is never retried.

- **Changed: `orq status` / `orq auth whoami` check the credential in force with
  the server.** A rejected token turns `authenticated` false and adds
  `auth_error` to `-o json` output. A failed check that cannot establish the
  credential's validity adds `auth_check_error` instead. The terminal view
  prints a warning. Previously `authenticated` was always `true` when a
  session file existed.

## [11.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v11.0.0) — 2026-09-25

- **Added: `orq traces thread --tool-max-chars <n>`** cuts what each tool
  call returned, and nothing else, the way `--max-chars` cuts a block; `0` is
  no cap. Unset, it follows `--max-chars`, so the default render is unchanged.
  The arguments on an assistant's tool call stay as `--max-chars` cuts them.

- **Changed: `orq traces thread` reads each Anthropic `tool_result` as a tool
  turn.** The Anthropic Messages API records tool results inside a user turn,
  next to whatever the user typed. Each result now renders as a `tool` turn of
  its own, answering its call and named after the tool, followed by the user
  turn with what remains; a user turn that held only results is gone. So
  `-i tool`, `-x tool` and `--tool-max-chars` reach the results and never the
  user's words, and `-i user` no longer shows tool output.

- **Added: `orq traces thread --exclude` / `-x`**, the complement of
  `--include`. `-x tool` is shorthand for `-i system,user,assistant,reasoning`:
  each tool result becomes `[omitted: N characters]`. It cannot be combined
  with `--include`.

- **Changed: `orq traces thread --include` no longer deletes the turns it
  leaves out.** A message whose role was not selected keeps its place, showing
  its role and `[omitted: N characters]` instead of its content, so a reader
  can still see that a tool returned something. N counts the characters the
  span recorded, not the labels a render adds; a marker for content the span
  did not record, or redacted, stays in place instead. Under `-i reasoning`
  every message's body becomes that stub. Reasoning left out of a turn that
  still shows its body is dropped without one. A message that held only
  reasoning, with reasoning left out, is a stub instead of `[content
  unavailable]`. In `-o json` a stub is a part `{"type": "omitted",
  "omitted_chars": N}`, and a stubbed assistant turn keeps its tool calls'
  `id` and `name` with `arguments` null, so a result still pairs with its
  call.

- **Changed: `orq traces thread` counts repeated reasoning markers.** A model
  that reasoned several times between two actions, with the reasoning recorded
  encrypted, rendered one `[encrypted]` line per item. A run of identical
  markers now renders once, as `[encrypted: 4 items]`; in `-o json` it is one
  `state` part with a `count`.

- **Removed: `orq traces thread --reasoning`.** `-x reasoning` does what
  `--reasoning=false` did, and `-i`/`-x` now cover every part of the
  conversation with one mechanism. A script passing `--reasoning=false` fails
  with an unknown-flag error; replace it with `-x reasoning`.

- **Changed: `orq traces thread -o json|yaml|toon` honours an explicit
  `--max-chars` or `--tool-max-chars`.** It used to ignore both silently.
  Without either flag the structured thread is still emitted whole. A cut part
  keeps the `[truncated: N more characters]` marker in its text and reports
  the count in `truncated_chars`. A `json` part that needs cutting keeps its
  type with the cut encoding in `text` and `value` null, and cut tool-call
  arguments move to `arguments_text` with `arguments` null, so a `value` or
  `arguments` present is always the recorded value; one recorded as a string
  stays a string, cut. Every format is cut by the same pass, so xml, markdown
  and the structured formats agree on what went.

## [10.3.1](https://github.com/orq-ai/orq-cli/releases/tag/v10.3.1) — 2026-09-23

- **Fixed: `orq traces thread` on Claude Code traces.** Given only a trace id it
  read the newest tool-execution span, one `Bash` result, instead of the
  conversation. Selection now tries model-call spans first, the main loop's
  before a subagent's, and tool executions last. The spans it reads also lost
  most of their content: OTel GenAI `text` parts, which carry their text under
  `content`, rendered as nothing, and `tool_call_response` parts rendered as
  unsupported. Both now render, in the default render and in `-o json`. The same
  rules read an `agent` or `model` role as the assistant, `human` as the user,
  and a tool message whose body is a bare `output`. A part the command cannot
  read now counts as dropped content, so selection keeps looking for a span
  that kept it, as it already did for content the collector dropped; `--spans`
  notes such a span as holding parts the command does not recognise rather than
  blaming the collector. When no span reads whole, that search stops after 25
  reads with a warning instead of reading every span in the trace. Anthropic
  server tools (`server_tool_use`, `web_search_tool_result`) read as tool calls
  and results.

  Tool results render as the tool returned them. A result the gateway recorded
  JSON-encoded a second time, as it does for server tools such as
  `orq:subagent` and `orq:advisor`, rendered as a quoted string of escapes; a
  tool's JSON holding a field named like `truncated` rendered as a truncation
  marker in place of the result; and a returned list of records split into one
  part per record. Each now renders as one value. A result is the tool's own
  data: only a recognised content list, such as MCP's `[{"type":"text"}]`, is
  read as parts, so a record with its own `type` or `text` field renders whole,
  even when its type resembles a content part.

## [10.3.0](https://github.com/orq-ai/orq-cli/releases/tag/v10.3.0) — 2026-09-22

- **Changed: `orq server use` accepts any host, not only a generated one.**
  `orq server use my.orq.ai` used to fail with `could not match server
  "my.orq.ai"` because `use` matched only the servers listed in the OpenAPI
  document, and a self-hosted deployment is never in that list. An argument
  that matches nothing there is now persisted as the default server, with a
  missing scheme filled in as `https://` and no warning about having done so. A
  numeric argument is still an index into the generated list, so `orq server
  use 9` still reports an out-of-range index. For a person the command now
  answers `Now talking to https://my.orq.ai.` instead of a `persisted: true`
  record; `-o json` and the other serializations are unchanged.

- **Changed: a rejected login session says what to do and where it happened.**
  Commands that resolve a workspace token (`orq launch`, `orq auth whoami`,
  `orq workspace use`, and the rest) answered a dead session with the API's
  bare `Invalid refresh token!`. They now add one unindented line naming the
  server and the remedy: `Your login for https://my.orq.ai has expired or was
  revoked — run 'orq auth login'.` The server is named because a session minted against a
  different host — after `--server`, `ORQ_SERVER` or `orq server use` — is the
  case that is otherwise invisible.

## [10.1.0](https://github.com/orq-ai/orq-cli/releases/tag/v10.1.0) — 2026-09-22

- **Added: `orq auth profile remove <name>`** (aliases `rm`, `delete`) deletes a
  stored profile from `credentials.json`. Until now the only way to drop one was
  editing that file by hand — the file holding live API keys. It removes the
  profile and nothing else: no server-side key is revoked, and no browser login
  is touched, since a login belongs to a server rather than to a profile. An
  unknown name fails with `unknown profile "<name>"` and changes nothing on
  disk. `-o json` returns `removed_profile` and `selection_cleared`.

  Removing the profile that `orq auth profile use` selected also clears that
  selection, so `orq auth profile current` reports no active profile rather than
  one that no longer exists. A `--profile` flag or an `ORQ_PROFILE` naming the
  removed profile is left alone: it belongs to the caller and outranks the
  stored choice anyway.

  Like the other profile-management commands, `remove` keeps working while the
  selected profile is unknown — deleting the broken profile is one of the ways
  out of that state.

- **Changed: `--columns` accepts one array projection,** such as
  `--columns 'settings.tools[].key'`, which renders that field from every
  element of the array. Exactly one `[]` is allowed per selector and a field
  must follow it; `--jmespath` remains the way to index or filter. Errors for a
  column no row carries are more specific: projecting through something that is
  not an array says so and names the prefix, and a selector containing `[` that
  does not resolve explains the rule rather than only reporting the miss. No
  previously accepted `--columns` value changes meaning, and `-o json` is
  unaffected.

- **Changed: `orq auth sessions` says how to use another login.** The table
  lists logins from other hosts without ever saying that the host is what
  selects one, so a usable login elsewhere now comes with a line naming it and
  the way to reach it. Which way depends on what chose the current host: with a
  persisted default it is `orq server set <that server>`, but under `ORQ_SERVER`
  or a profile-bound server that command would be outranked, so the line names
  those instead. `--server <that server>` is offered throughout for one call.
  The command's help adds the rest: logins are per host, and `orq switch` moves
  workspace and project inside one rather than between them.

- **Changed: `orq auth setup` now runs the `orq setup` wizard.** It used to be
  bartolo's generic credentials wizard — choose an auth type, name a profile,
  paste a key — which since the profile rework opened by demanding a profile
  name, even though this CLI puts nobody on a profile by default. The path
  still resolves, hidden, so muscle memory lands on the real wizard, and it now
  takes `orq setup`'s flags on top of the global ones. `--profile` still names
  the credential the wizard authenticates with, and is where a key passed with
  `--api-key` is saved (it is the global flag now; the local one only shadowed
  it) — a bare run signs you in instead of creating the profile bartolo's
  wizard would have. `--type` is gone: it chose a bartolo auth handler, and
  this CLI has only ever registered one. Neither removal is breaking, because
  the old command prompted from its first line and was refused under
  `--no-input`, so no script could reach either flag. To write a key to a named
  profile without the wizard, use `orq auth profile add <name>`; to sign in,
  use `orq auth login`.

## [10.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v10.0.0) — 2026-09-21

- **Changed (breaking): `orq traces conversation` is `orq traces thread`
  again,** reverting the 9.0.0 rename. `conversation` and its `conv` alias are
  gone; the old spelling is restored unchanged, and the `xml` render frames the
  turns in `<thread>` again. Flags and the `-o json` schema were never touched
  by either move.

## [9.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v9.0.0) — 2026-09-20

- **Changed (breaking): `orq traces thread` is now `orq traces
  conversation`,** with the short alias `orq traces conv`. `thread` is gone in
  this release rather than kept hidden and warning for one, which the stability
  contract above otherwise asks for: the old spelling was dropped deliberately,
  so scripts calling it must be updated now. Every flag is unchanged, and so is
  the `-o json` schema; the `xml` render now frames the conversation in
  `<conversation>` rather than `<thread>`, so anything matching that tag needs
  updating too.

## [8.6.6](https://github.com/orq-ai/orq-cli/releases/tag/v8.6.6) — 2026-09-15

- **Fixed:** `orq setup` failed with `no TTY available for browser login` when
  run without a terminal and no credential existed, and the remedy it named —
  pass `--api-key` — was circular, since `setup` is the command that mints that
  key. It now starts the OAuth device flow instead, which needs no terminal, so
  coding agents and piped shells can complete clean-machine onboarding without
  first running a separate login command. An explicit `--no-input` (or
  `ORQ_NO_INPUT`) still fails immediately rather than waiting for an approval
  nobody is there to give: a pipe means "cannot prompt", the flag means "nobody
  is watching", and only the second is a reason not to log in.
- **Fixed:** the device-login poll took its cadence from the server with no
  floor, so a response naming a zero-second interval re-requested as fast as the
  network allowed — thousands of requests over one device code's lifetime. A
  missing interval now uses the protocol's five-second default, and an explicit
  zero is floored at one second.
- **Fixed:** `orq setup` and `orq connect` printed nothing at all when run
  without a terminal. Their progress output was suppressed whenever `--no-input`
  was in force, and a missing TTY forces it — so the callers most in need of the
  narration were the ones silenced, and a piped `orq setup` waiting on a device
  login had no way to show the URL and code it was waiting for. Suppression now
  follows an explicit `--no-input` only: a piped setup prints the device-login
  instructions, while an explicit unattended run fails before starting that
  flow.

## [8.6.5](https://github.com/orq-ai/orq-cli/releases/tag/v8.6.5) — 2026-09-15

- **Changed (breaking): `orq` no longer reads `.env` or `.env.local`.** The
  directory you happened to stand in decided which credentials the CLI sent,
  with nothing in the output saying so. `ORQ_API_KEY` in a project `.env` is
  now ignored; export it, put it in a profile, or set `ORQ_DOTENV=1` to opt
  back in for that command. There is deliberately no config-file equivalent.
  When loading is on, `orq doctor` reports a `dotenv` auth source and names the
  file, so a key from a file is never mistaken for one you exported. Only
  `ORQ_`-prefixed variables are imported, so a project `.env` no longer leaks
  `OPENAI_API_KEY` or `DATABASE_URL` into the CLI process.
- **Fixed: `orq auth logout` no longer points at an inert `.env`.** It warned
  that `./.env` "still sets ORQ_API_KEY and orq loads it automatically" even
  when nothing had been loaded, sending users to edit a file that was not
  signing them back in. The warning now names only a file the key was actually
  imported from, and covers `ORQ_TOKEN` and `ORQ_AUTHORIZATION` alongside
  `ORQ_API_KEY`.
- **Fixed: `--no-input` reaches every prompt.** A prompt raised below the
  command layer could still block an unattended run.
- **Fixed:** commands no longer rewrite `~/.orq/credentials.json` on their own.
  A profile an older build stored with `"type": "apikey"` was corrected in
  memory on every run, and the next command that saved credentials, such as
  `orq auth profile add`, wrote that correction to disk. The same correction
  hid every other profile from `orq auth profile list` and could fail requests
  with `profile "default" has no API key`. Those profiles now authenticate as
  stored and the file is left untouched.

## [8.6.3](https://github.com/orq-ai/orq-cli/releases/tag/v8.6.3) — 2026-09-14

- **Fixed: `orq connect skills` now offers to replace conflicting skills.** When
  a bundled skill already exists but is not managed by orq, one confirmation
  covers all conflicts instead of only reporting each one as “left alone.” A
  declined prompt or unattended run keeps the existing skills unchanged, while
  `--yes` accepts the replacement.

## [8.6.0](https://github.com/orq-ai/orq-cli/releases/tag/v8.6.0) — 2026-09-14

- **Changed: `orq update` says what it is doing, and the child installer stops
  greeting you.** The versions are printed before the install starts
  (`Updating orq 8.0.0 -> 8.5.2 (npm)`) rather than only once it finishes, so a
  slow npm or download is no longer an unexplained wait. npm's own output is
  captured and replayed only if npm fails, which drops `changed 2 packages in
  2s` from a successful update while keeping the E404 or EACCES that explains a
  failed one. install.sh is run in a new quiet mode that leaves out its banner,
  its installer/platform/version block, the download progress bar and the
  next-steps epilogue — all of which introduce a first install, not an in-place
  update — while every `!` warning and every error still prints. `-o json` is
  unchanged. The quiet mode is available to anyone running install.sh directly
  as `ORQ_CLI_QUIET=1`.
- **Fixed: `--no-input` no longer refuses `orq auth profile add` when the key
  is supplied.** `orq auth profile add ci --api-key-file ci.key` (or the key as
  an argument) never prompts, so it now runs under `--no-input`/`ORQ_NO_INPUT`.
  Only the form that would prompt, a name with no key, is still refused, and
  its error now points at `--api-key-file`.
- **Fixed: `orq launch gemini --help` and `orq launch claude --help` name the
  router surface they speak.** Both read as if they used the shared
  OpenAI-compatible one: gemini is on the Gemini-native API (`/v3/google`) and
  takes a bare model id rather than a `provider/model_id`, and claude is on the
  Anthropic-native API (`/v3/anthropic`).
- **Fixed: `orq launch <agent> --help` no longer refreshes the installed
  skills.** A help invocation launches nothing, so it now prints the help text
  alone instead of the skills-update and skills-directory warnings first.

## [8.5.0](https://github.com/orq-ai/orq-cli/releases/tag/v8.5.0) — 2026-09-10

- **Added: `orq launch gemini`.** Gemini CLI joins the launch agents, wired
  through the orq AI Gateway with the session's own credentials. It speaks the
  Gemini-native wire at `/v3/google` and is configured through
  `GOOGLE_GEMINI_BASE_URL` and `GEMINI_API_KEY`; set `ORQ_GEMINI_BASE_URL` or
  `GEMINI_MODEL` to override. Because gemini is not on the shared router it
  ignores `ORQ_GATEWAY_URL`, the same way `orq launch claude` does, and it runs
  against a session-scoped `GEMINI_CLI_HOME`, so its own extensions, skills and
  session history are not visible for that run.

## [8.3.0](https://github.com/orq-ai/orq-cli/releases/tag/v8.3.0) — 2026-09-09

- **Changed:** paginated list commands render a table at a terminal instead of a
  full TOON dump. `orq logs search`, `orq traces search`, `orq reporting query`,
  `orq webhooks query` and `orq knowledge-bases list-chunks-paginated` print one
  row per item, `No results.` on an empty page, and a footer line such as `N
  shown, more available`. The rc line adds `orq sessions list`, which its own
  schema also marks as paginated. Piped output and any explicit
  `--output-format` (including `--json`) are unchanged, as are exit codes, so
  scripts see exactly what they saw before. This comes from bartolo v0.13.0,
  which classifies these responses as collections from the schema's pagination
  metadata.
- **Changed:** `--columns` now applies to those same commands. It previously
  printed `--columns was ignored: this output is not a table.` on them; it now
  selects the table's columns, and a name that is not a field of the returned
  items fails with `--columns: "<name>" is not a field of the returned items`
  rather than being ignored.

- **Added: `orq traces thread --format`**, which chooses the render for one
  run: `xml` (the default), `markdown`, `json`, `yaml` or `toon`. Markdown is
  the plain-headings reading view; `xml` remains the one to trust when a span's
  own text may imitate the surrounding structure, since it escapes framing.
  `--format` outranks `-o`, so a shell that pins a global format can still ask
  this command for something else.

- **Removed: the global `--json` flag.** Use `-o json`, which it was an alias
  for. Two spellings for one request meant `--json -o yaml` asked for two
  formats at once, and the alias had to guess which one won. `ORQ_JSON` goes
  with it; `ORQ_OUTPUT_FORMAT=json` is the environment spelling. Removed
  without the usual release of notice because the CLI has not been announced
  yet and no published script depends on it.

- **Changed:** the time-scoped query commands default to the last 7 days when
  neither `--from` nor `--to` is given, instead of failing on the required
  fields: `traces search`, `traces query-oql`, `traces aggregate`, `logs
  search`, `logs query`, `logs aggregate`, `logs get-patterns`, `logs
  get-context` and `reporting query`. An end you pass yourself is untouched,
  and a body supplied on stdin or with `--from-file` is sent exactly as given.

- **Added:** `orq traces thread` reads a Responses span's conversation from the
  stored response the span names in `gen_ai.response.id`, instead of rendering
  the item counts the span keeps in place of the turns. A span recorded through
  the Responses API stores `openresponses.input` as `{"items":{"count":7}}` —
  the shape of a conversation without the conversation — so what rendered as
  `[content unavailable: 7 items]` is now the seven turns, tool calls and
  recorded reasoning included. The thread's source header gains a `response`
  attribute (`response_id` in `-o json`) naming where the turns were read from,
  set only when the span itself did not carry them. Only ids the orq gateway
  minted (`resp_…`) are fetched; a provider's own response id is recorded in
  the same field and resolves to nothing, so it costs no request.

- **Changed:** `orq traces thread --spans` distinguishes the three states its
  `NOTE` column used to spell "content dropped by the collector": content the
  span never recorded, content recorded in a stored response that could not be
  read, and content dropped with no stored response named. The selected span
  now keeps its note too — a `*` row with turns that are all unavailable said
  nothing about itself before.

- **Fixed:** `orq traces thread` reads a trace whose root span is an evaluator.
  The evaluator subtree is skipped so a judge's conversation is never returned
  in place of the conversation it judged; when the judge is the whole trace
  that skip left nothing, and the command failed with "no supported
  conversation found" on a trace it could read. The exclusion now lifts when
  honouring it would leave no span at all, and says on stderr that it did.

- **Changed:** every "not found" now names the project it looked in. A read by
  id answers within the active project, so an id recorded in a sibling project
  came back as a bare `HTTP 404: trace span not found` that reads as "this does
  not exist" — the one thing it does not mean. Any command, generated ones
  included, now adds one line: ``Looked in project "pydata2026"; ids are read
  within one: `orq projects use <key>` to switch.`` Only for a login session: an
  API key carries its own scope and `orq projects use` does not change it, so
  key-authenticated runs are left alone. The hint is the whole change: nothing
  goes looking for the id in other projects, because nothing can — an access
  token carries the projects it may read, and a workspace-level one covers only
  the projects the login is a team member of.

- **Fixed:** the rc binary (`@orq-ai/cli-rc`) reads stored Responses payloads
  too. `orq traces thread` gained that read in the stable binary only, so the
  same trace rendered `[content unavailable: 7 items]` on rc and the turns on
  stable.

- **Changed:** `orq traces thread --spans` says why a span holds no
  conversation instead of leaving `no conversation recorded` to cover every
  cause. A span whose request was rejected reports the error it recorded
  (`the span failed (BadRequestError), so no conversation was recorded`); a
  span that recorded a prompt with no reply — what the orq agent runtime writes,
  keeping the reply out of the trace — reports that rather than passing as
  complete, and selection now keeps looking at sibling spans for one that holds
  the answer; a span naming the provider's own response id says so instead of
  claiming it named no stored response; and a stored response that could not be
  read reports the status, so a 404 (gone) reads differently from a 401 (still
  there, not readable now). Naming a span (`orq traces thread <trace-id> <span-id>`) warns with the
  same note rather than rendering `[content unavailable]` silently.

- **Changed:** `orq traces thread` picks the span to read by depth in the span
  tree first — the model call under an agent under the trace — and only then by
  start time between siblings. It went by start time alone, which compares
  clocks across services: a root span whose recorded start lands after its own
  children was read instead of the model call inside it.

- **Added:** `orq traces thread --spans` lists the trace's spans in the order
  selection reads them, with a note on each it passes over (`evaluator`, `no
  recorded detail`) or reads despite that (a span the trace names as its
  leading or root is tried whatever the listing said) — the pick was
  previously invisible, and
  a reader who got a conversation they did not expect had no way to see what it
  was chosen between or which span id to pass as the second argument. Prints a
  Each span shows how many turns it holds (`TURNS`, `"messages"`), which is what
  says whether the right span was picked; filling that column reads the spans
  listed, up to 25 per run. A span that was read and passed over says why in the same column (`no
  conversation recorded`, `content dropped by the collector`, `could not be
  read`), which is the usual question a surprising thread raises.
  The span the command settles on is marked `*` in the table and `"selected":
  true` under `-o json` — which is not always the first one tried, since a span
  that comes back with content dropped loses to a later one that kept the
  turns. Prints a table for a person, and `{"spans": [...]}` under `-o json`. A trace that lists
  no spans says so on stderr: a trace summary carries both a record `id` and a
  `trace_id`, and this command takes the `trace_id`.

- **Added:** `orq traces thread --match <regex>` keeps the messages whose
  recorded text matches, searching everything a render shows — message text,
  reasoning, JSON values, and tool calls by name, id and arguments. Matching is
  case-insensitive; use the inline `(?-i)` flag to respect case. Composes with
  `--include` and `--slice`.

- **Added:** `orq traces thread --include` (`-i`) renders just the parts of the
  conversation you name — `system` (which covers `developer`), `user`,
  `assistant`, `tool` and `reasoning`. A selection naming no role keeps every
  role, so `-i reasoning` is the recorded thinking from all of them. It applies to every
  render, `-o json` included. `--reasoning=false` still works as the shorthand
  it always was; asking for both at once is an input error rather than a
  silently empty thread.

- **Added:** `orq traces thread` gains a `markdown` render alongside its
  existing XML default, reachable from `-o markdown`. Unlike XML, the
  Markdown view does not escape recorded content — escaping every heading and
  code fence would defeat a view meant to paste into a chat client or ticket —
  so read untrusted traces as XML, whose framing a span cannot forge.
- **Fixed:** `orq traces thread -o table` no longer prints a structured dump
  where the identical default printed the readable thread. The command branched
  on whether the format flag had been set rather than on the format it resolved
  to, so asking for the CLI-wide default explicitly changed the output. Naming
  `table` explicitly — `-o table` — is now an input error naming the formats
  this command does render. `-o json`, `-o yaml` and `-o toon` are unchanged.
- **Changed:** `-o` is the only way to ask `orq traces thread` for a format.
  `ORQ_OUTPUT_FORMAT` and the config file's `output-format` are standing
  defaults for every command in a shell or on a machine, so one naming `json`
  would have replaced this command's readable render without asking, and one
  naming `table` would have failed a command whose formats are its own. Neither
  is read here. `xml` and `markdown` are not values the rest of the CLI
  accepts, so a config file or an exported variable naming either now fails
  this command exactly as it already failed `orq version` and every other
  command — this one command used to be exempted from that check, which is what
  made a config the rest of the CLI refuses look like it worked.
- **Fixed:** an invalid `orq traces thread --slice` expression reports the
  accepted grammar (`2`, `2:`, `:-1`, `1:3`) instead of surfacing a Go
  `strconv.Atoi` error, and an index too large to hold is reported as out of
  range rather than as a grammar mistake. Both exit as input errors.

## [8.2.0](https://github.com/orq-ai/orq-cli/releases/tag/v8.2.0) — 2026-09-09

- **Added: `orq launch copilot`.** GitHub Copilot CLI joins the launch agents,
  wired through the orq AI Gateway with the session's own credentials. It rides
  the OpenAI-shaped router at `/v3/router` and is configured through the
  `COPILOT_PROVIDER_*` variables Copilot reads for a BYOK provider, so there is
  no config file to write or clean up; set `ORQ_COPILOT_BASE_URL` or
  `COPILOT_MODEL` to override. Copilot takes one active model per session, so
  `--models` is not offered. Launching an agent that has no orq skills
  directory registered now says so rather than reporting success having linked
  nothing.

## [8.0.1](https://github.com/orq-ai/orq-cli/releases/tag/v8.0.1) — 2026-09-08

- **Fixed:** `orq setup --server <host>` no longer dies with a raw nginx `405 Not
  Allowed` page right after the browser approval on a deployment that does not
  route the identity RPC. The profile is read from whichever endpoint the host
  serves — `POST /v3/rpc/identity/.../GetProfile`, or the REST endpoint it
  replaced (`GET /v2/api/me`) when the first answers 404 or 405. A 401 or a 5xx
  is the service itself talking and keeps its own error, so a dead credential is
  still reported as one, and a host routing neither endpoint now gets a message
  naming both URLs and both statuses instead of the proxy's HTML page.
- **Changed:** the endpoint that answered is recorded on the session
  (`profileTransport`) and used first from then on, so a host without the
  identity RPC no longer pays a failing request before every profile fetch —
  this runs on `orq whoami`, `orq workspace use` and every command that resolves
  a workspace token, not only on setup. Sessions written before this field
  existed try the RPC first, exactly as they did.
- **Added:** `orq doctor` reports `config.profile_transport` and, on a host that
  does not route the identity RPC, warns on `profile_base_url` instead of
  calling a 404/405 there "Reachable" and adds a `profile_legacy_url` check for
  the endpoint actually in use.

- **Fixed: `orq auth login` no longer discards what `orq setup` recorded.** A
  second login rewrote the session from scratch, dropping the gateway key minted
  for the coding agents, its id, expiry and scope, and the active project. Three
  things followed: `orq setup` stopped reusing the key and minted a fresh one on
  every login, orphaning the last; the key id `orq auth logout` reads to offer a
  revoke was gone, leaving a credential valid for 90 days; and `--workspace`
  went back to being a silent no-op, because the rule that lets the exported
  `ORQ_API_KEY` defer to your login identifies that key by comparing it against
  the session's copy. Agents already wired keep working throughout — `orq
  connect` writes the key into their own configs.

  A login as a different user still inherits none of it, and now says so: it
  names the dropped key id and how to revoke it, and warns that the previous
  user's exported key still takes precedence until you run `orq setup`. A login
  that moves workspace keeps the gateway key, whose own workspace is recorded
  with it, but not the active project, which belongs to the workspace it was
  chosen in. A session file that cannot be read is reported rather than
  overwritten in silence.

## [8.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v8.0.0) — 2026-09-07

- **Removed: `orq auth add-profile` and `orq auth list-profiles`**, the
  deprecated spellings announced for removal in 7.0.0. Use `orq auth profile
  add` and `orq auth profile list`. Both were already hidden from `--help` and
  printed a deprecation notice; they now leave `surface.json`.
- **Changed: removing an already-deprecated command or flag no longer cuts a
  major.** The [stability contract](#stability-contract) still requires a
  removal to be announced a release ahead, with the old spelling kept working,
  hidden and warning, until then — but that announcement is what costs callers
  their attention, so the removal following it is a minor. A command or flag
  that disappears without such a notice is still a major.
- **Fixed:** table output renders nested columns instead of dropping them, and
  a list operation is classified from the schema's own metadata rather than
  guessed from its name, so list-shaped responses format as tables more
  reliably. Both come from upgrading the bartolo generator and runtime to
  v0.12.0.
- **Fixed:** a generated command whose `after` handler returns something other
  than an object now fails with an error naming the handler and the type it
  returned, instead of panicking on a type assertion.

## [7.3.0](https://github.com/orq-ai/orq-cli/releases/tag/v7.3.0) — 2026-09-07

- **Added:** `orq doctor` and `orq connect --status` now report the version of
  the installed orq agent-skills bundle. Human output shows the installed
  bundle version, sourced from the source commit when available and otherwise
  the content fingerprint, while `doctor --json` exposes the full value as
  `checks[id=skills].details.version`.
- **Added: `orq auth sessions`,** which lists saved logins by host, including
  workspace, project, user, status, and the active server. It also surfaces
  malformed sessions so they can be repaired.
- **Fixed:** `--no-input` now refuses `orq auth profile add` before it can
  prompt for a key.
- **Note:** deprecated `auth add-profile` and `auth list-profiles` aliases
  remain until the bartolo generator bump removes them.

## [7.2.0](https://github.com/orq-ai/orq-cli/releases/tag/v7.2.0) — 2026-09-07

- **Added: `orq traces thread` renders a conversational trace span as readable text.**
  It normalizes Chat Completions, Responses, and flattened OpenTelemetry GenAI
  payloads, uses the newest detailed non-evaluator conversational span (with
  the trace's leading/root spans as resilience fallbacks), and supports
  `--slice` for selecting messages. System and developer messages are ordinary
  indexed messages, and a message's index is its `--slice` position. Messages
  are demarcated with XML
  tags, so neither a span body nor a recorded id, name, or model that happens to
  contain the renderer's own framing can forge a turn, and the opening tag reports the trace, span, dialect, model,
  duration, and token count it was read from — plus a status only when the span
  failed. Each rendered block is cut to `--max-chars` characters (4000 by
  default, `0` for no cap), so one huge tool result cannot flood the output;
  the cut says how much it left out and never breaks the framing. Every kind of tool call is
  rendered as one, including the Responses built-ins (`web_search_call`,
  `mcp_call`, and the rest); thinking is lifted out of message bodies into
  reasoning and can be dropped with `--reasoning=false`; and content that
  cannot be rendered, such as an image or a file, is named by its URL or
  filename. Agent spans that serialize Responses items into `gen_ai.input`,
  spans that record a whole turn as bare text, and tool calls and results
  carried as message content parts are all normalized rather than silently
  dropped. When the selected span is missing content the collector never
  stored, the remaining spans are searched for one
  that kept the same conversation intact. Explicit `--json`, `-o yaml`, and
  `-o toon` return the canonical structured thread; content retained only as a
  count is shown explicitly as unavailable rather than invented.
- **Fixed: `orq models` listed `list` twice.** The schema names both
  `GET /v2/models` and `GET /v3/router/models` `models list`, so help printed the
  name twice and one of the two commands was unreachable. `orq models list` still
  lists the workspace catalogue; the AI Router listing is now
  `orq models list-preview` — preview because it returns only id, object, owner
  and creation time, with no enablement, pricing, capability or model-type data
  (ENG-2307).

## [7.1.0](https://github.com/orq-ai/orq-cli/releases/tag/v7.1.0) — 2026-09-06

- **Added: interactive API commands now say when an exported API key is used instead
  of the active user profile.** The `Using ORQ_API_KEY from environment` banner
  names the variable that actually supplied the key — `ORQ_TOKEN` and
  `ORQ_AUTHORIZATION` are reported under their own names, so the line says which
  one to unset. It never includes the credential, is written to stderr, and shows
  only when stderr is a terminal — `orq x | jq` still sees it, `2>/dev/null`
  and explicit machine formats do not. Set `ORQ_NO_API_KEY_NOTICE` to any
  non-empty value to hide it.

## [7.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v7.0.0) — 2026-09-04

- **Breaking:** `--profile` names a saved API-key profile and nothing else. A
  browser login belongs to a server: `~/.orq/sessions/<host>.json`
  (`my.orq.ai.json` for the hosted service), chosen by `--server`, `ORQ_SERVER`
  or `orq server set`. `orq auth login --profile x` is an error; use `--server`
  for another host. While a profile is in force the session is not consulted,
  and `orq whoami` / `orq doctor` report the profile. Existing session files
  are renamed to their host on the next command; a second file for the same
  host is kept as `<name>.json.deprecated`. The gateway key `orq setup` minted,
  including its workspace and project scope, moves from `credentials.json`
  into the session file, and a keyless profile this CLI wrote is deleted. A
  keyless profile with none of this CLI's fields is left alone.
- **Breaking:** a profile that is selected but not configured is now refused up
  front, naming where the selection came from (`--profile`, `ORQ_PROFILE` or
  `orq auth profile use`) and how to drop it. The commands that create, list or
  unselect a profile, and those that never call the orq API (`doctor`,
  `version`, `update`, `orqi`), still run. Previously such a name reached
  bartolo, which aborted every command with `no authentication handler
  configured`.
- **Added:** `orq launch` and `orq orqi` pass the resolved server to the child
  as `ORQ_SERVER`, so a nested `orq` and orqi stay on the host the parent
  chose. The environment variable is the contract; no `--server` argument is
  forwarded.
- **Changed:** when migration finds a gateway key whose login is already gone,
  it says so and prints `orq api-keys delete <id>`. Logout never revoked that
  key server-side, so dropping it silently left a working credential with no
  local record of its id.
- **Breaking:** `orq auth logout` clears the browser session only. It no longer
  deletes a saved API-key profile, so after `orq auth login --api-key` a logout
  leaves that profile authenticating; remove it with `orq auth profile clear`
  or by deleting the entry.
- **Changed:** `orq auth login --profile x` is an error for a *browser* login
  only. `orq auth login --profile x --api-key sk-…` still writes the key into
  profile `x`.
- **Changed:** the profile in force is exported to child processes as
  `ORQ_API_KEY`, so `orq --profile x launch <agent>` and `orq --profile x orqi`
  authenticate the program they start with that profile's key. It now applies to
  `ORQ_PROFILE` and `orq auth profile use` as well as the `--profile` flag, and
  the other key variables are cleared rather than left beside it.
- **Changed:** `orq doctor` reports a profile that is in force but carries no
  `api_key` as `misconfigured` rather than claiming the environment key
  authenticates: bartolo does not fall through from a selected profile.
  `orq whoami` shows the same profile's key as unset instead of masking an
  empty value, and its `--json` payload now carries `session_file`.
- **Changed:** a session file that cannot be parsed is skipped with a notice
  naming the path, instead of aborting every command. Migration still fails
  closed where it is about to delete a credential's last copy.
- **Deprecated:** `auth list-profiles` and `auth add-profile` print a notice
  and are hidden from `--help`; use `auth profile list` and `auth profile add`.
  Removed in the next minor. `auth list-profiles` now renders bartolo's own
  listing and shows saved API-key profiles only — a browser login is a session,
  reported by `orq whoami`.
- **Fixed: `orq launch` authenticates with the API-key profile in force**
  (`--profile`, `ORQ_PROFILE` or `orq auth profile use`) without reading the
  login session, so a profile with no login on the resolved server still
  launches. A profile with no `api_key` is an error naming the profile rather
  than a fall-through to the session, matching how bartolo treats a selected
  profile everywhere else.

- **Fixed: `orq launch` now uses the key `orq setup` minted even when
  `~/.orq/env` is not sourced.** Credentials were resolved from `ORQ_API_KEY`
  and then straight from the login session, so a shell that had not sourced the
  env file launched the agent with the session's workspace token. That token
  lives about an hour and is written into the agent once, so long sessions met
  a 401 while a 90-day key sat unused in `credentials.json`. The saved key now
  sits between the two: it wins when it was minted for the workspace the login
  currently selects and has not expired, and the session token remains the
  fallback for everything else. When launch does fall back to the session
  token it now says so on stderr and points at `orq setup`, instead of handing
  the agent an hourly credential in silence.

## [6.2.1](https://github.com/orq-ai/orq-cli/releases/tag/v6.2.1) — 2026-09-03

- **Fixed: `orq setup` now shows the project picker during ordinary terminal
  setup.** With multiple projects it previously prompted only when the optional
  `-i` flag was present, so the default interactive flow selected the
  workspace's default project without asking. Non-interactive and `--no-input`
  runs still use that default without prompting, and a sole project is still
  selected automatically. `--yes` answers confirmations and does not pre-answer
  the picker: an unattended run at a terminal wants `--project` or `--no-input`.

- **Fixed: prompts are gated on the streams they are drawn on.** The check that
  decides whether `orq` may ask a question read stdin and stdout, but every
  prompt is written to stderr. `orq setup 2>setup.log` therefore drew its
  question into the log file and waited on a terminal that looked hung, while
  `orq setup > out.json` refused to ask a question that would have been
  perfectly visible. It now reads stdin and stderr.

- **Fixed: a setup that cannot list projects no longer mints a workspace-wide
  key.** When the project step made no new selection — the listing failed, the
  workspace had no selectable projects, or it had no default — the key created
  next was scoped to nothing, even though the session still named an active
  project. The step now carries that project forward, so the key matches what
  the session claims.

## [6.2.0](https://github.com/orq-ai/orq-cli/releases/tag/v6.2.0) — 2026-09-02

- **Added: time flags accept relative values.** `--from`, `--to`, and any other
  field or parameter the schema marks `format: date-time`, now take a bare date
  (`2026-08-31`), a date and time read as UTC (`2026-08-31 14:00:00`), or a
  relative value such as `24h`, `7d`, `2w`, `30m`, `now`, `now-24h`, `now+1h`. A
  bare duration always means "ago", so `--from 24h --to now` is the last day.
  Values are normalized to RFC 3339 before the request is sent, and an
  unparseable one fails locally, naming the accepted forms, instead of reaching
  the API and returning a protobuf timestamp error. Full RFC 3339 keeps working
  unchanged, with `Z` or a numeric offset. This covers `orq traces search`,
  `traces aggregate`, `traces query-oql`, `logs query`, `logs search`, `logs
  aggregate`, `logs get-patterns` and `logs get-context`. A body supplied through
  `--from-file` or stdin is sent as written and is not normalized (RES-1489).

- **Changed: commands taking positional arguments now document them.** `orq logs
  get id`, `orq agents retrieve agent-key` and the rest carry an `## Arguments` section
  in `--help`, listing each required argument with its description, its enum
  values and, for a timestamp, the forms it accepts. Those reached the user only
  as a bare name on the usage line before.

## [6.1.0](https://github.com/orq-ai/orq-cli/releases/tag/v6.1.0) — 2026-09-02

- **Fixed: the key `orq setup` exports no longer shadows the session.** When
  `ORQ_API_KEY` holds exactly the key setup minted and wrote into `~/.orq/env`,
  and a session exists, the session wins — that key is ours, not a deliberate
  override, and letting it rank first made `orq workspace use` and `orq projects
  use` silent no-ops on every machine that had run setup and sourced the file.
  Any key we did not mint, and any key in a credentials profile, still wins.

- **Added: `orq setup` asks which project to work in**, between authenticating
  and creating the key. It skips itself when the workspace has one project or
  none, never offers to create one, and is skipped entirely on an `--api-key`
  run, which has no session to record the choice on. `--project <id|key|name>`
  pre-answers it and `--no-project` skips it.
- **Changed: the key `orq setup` mints is scoped to the selected project.** It
  is the credential the coding agents use for model calls, so a config file
  another program reads can no longer reach the rest of the workspace. A saved
  key belonging to a different project is replaced rather than reused. Keys
  minted before this stay workspace-wide until they expire. This does not
  affect the agents' MCP tools, which authenticate over OAuth.

- **Added: an active project.** `orq projects use <project>` selects one by id,
  key or name and persists it, and every later invocation mints its access
  token scoped to that project — the server then narrows both reads and creates
  to it, so `orq agents list` shows that project's agents and `orq agents
  create` lands there without a `--project-id` on every call. `orq projects
  use` with no argument prints the active project (or opens a picker at a
  terminal); `--clear` unsets it.
- **Added: a global `--project` flag (`ORQ_PROJECT`)**, a per-invocation
  override that takes a project id, key or name. Under an explicit API key
  there is no session token to narrow, so it fills the command's own
  `--project-id` instead; an explicit `--project-id` always wins.

- **Added: `orq status`**, aliased to `whoami`. It shows the active user,
  workspace, and project, plus which credential the next command will
  actually authenticate with and that credential's scope — all projects, or
  one. A key can outrank the session, so "signed in as X" on its own can
  describe a state no command runs in. The old hidden `orq whoami` keeps
  working. The `credential` object in `orq status --json` gains a `scope`
  field, which reads `unknown` for the opaque key shape rather than claiming
  workspace-wide reach it cannot see, and its `source` can now be `session`
  alongside the environment variable and named-profile answers it already
  gave. It is `null` only when there is neither a session nor a configured
  key — a state in which `orq status` reports that you are not logged in.
- **Added: `orq switch [workspace] [project]`**, which picks a workspace and
  then a project in one walk. It is two stages rather than one combined
  picker on purpose: the project list needs a token for the workspace it
  belongs to, so a single picker would mint a token for every workspace the
  user can see. Without a terminal it requires both halves named: it rewrites
  your whole identity, and guessing at either half would replace a
  deliberately chosen project with the workspace default and report success.
  To move workspace alone, `orq workspace use <workspace>` leaves the project
  untouched, and still re-asserts rather than failing when given no argument.
- **Fixed: `orq workspace use <other>` no longer leaves the previous
  workspace's project on the session.** The active project belongs to the
  workspace it was chosen in, so carrying it across a move left every later
  command asking for a token narrowed to a project the new workspace does not
  contain. The clear now lives in the one place both `workspace use` and
  `switch` go through, and only fires when the workspace actually changes —
  re-asserting the workspace already active keeps the chosen project.
- **Fixed: `orq status` names the credential of an `ORQ_TOKEN` or
  `ORQ_AUTHORIZATION` user.** It resolved the key from `ORQ_API_KEY` and the
  profile's `api_key` only, so those users got no `key:` line and a `null`
  `credential` while the session line was still printed — describing a state
  no command runs in. The `source` now names whichever of the three variables
  (or the profile) actually wins.
- **Changed: `orq status` marks the active project as inactive** when a
  credential outranks the session, instead of printing a project no command
  will narrow a token to.
- **Fixed: credential introspection now reads every token shape in
  circulation**, not just the opaque `sk-orq-<ULID>-<secret>` one. A
  workspace JWT (`workspace_id`, `key_id`) and a project JWT (`workspace_id`,
  `projects[]`, no `key_id`) previously reported as unknown, which is most
  keys in a real credentials file. The `sk-orq-` prefix is optional on the
  JWT shapes, since dashboard-issued keys arrive without it. This affects
  `orq status` and `orq doctor` only — the claims are unverified and never
  grant access.
- **Added: `orq doctor` and `orq setup` diagnose rejected project-scoped
  keys.** A project-scoped JWT has no `key_id`, so the diagnosis now falls
  back to matching the masked token the key-list endpoint returns
  (`eyJhbG********kK-d2A`) — without it, the diagnosis that explains a
  rejected key went silent for exactly the keys `orq setup` now mints. A
  mask whose visible head is too short to identify a single key is ignored
  rather than guessed at.
- **Changed: `orq doctor`'s gateway-key check reports the state that actually
  holds.** It used to warn that commands "will be refused" and tell you to
  unset `ORQ_API_KEY` even where the session already wins, which was false
  advice and a no-op remedy; that machine now gets a `pass` row. The warning
  is kept for a key we did not mint, and it now also fires when a minted key
  is exported with no session behind it.

## [6.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v6.0.0) — 2026-09-02

- **Added:** `-o table` renders a list command as a table, and it is the default
  for a list at a terminal. Piped, redirected and explicitly formatted runs are
  unchanged — they still serialize to TOON, so no script's output moves. Pin a
  serialization with `orq default-format toon` to opt out; `orq default-format
  table` restores tables.
- **Added:** `--columns id,name` picks and orders the columns of a table.
- **Added:** an `orq auth profile` command group — `add`, `list`, `current`,
  `use`, `clear`. `auth add-profile` and `auth list-profiles` keep working.
- **Changed:** `orq auth add-profile` is still supported and works when invoked
  by name, but it is hidden from help output; use `orq auth profile add` to
  discover the current spelling.
- **Changed:** a credentials profile now outranks `ORQ_API_KEY` and `ORQ_SERVER`
  rather than losing to them, and a profile named with `--profile` that has no
  key is an error instead of a silent fall-through to whatever key is exported.
  If you saved an API-key profile once and now export `ORQ_API_KEY` for a
  different workspace, the saved profile wins and the exported key is ignored —
  the calls go to the profile's workspace, silently. `--profile ""` turns
  profiles off for a single call.
- **Changed:** the gateway key `orq setup` mints, its id and expiry, and the
  workspace it was minted for moved out of `profiles.<name>` in
  `credentials.json` into a `state` section of the same file. Existing files are
  migrated in place on the next command: the fields move, and a profile this
  CLI wrote that is left holding no API key is deleted. A keyless profile with
  none of those fields is someone else's and is left alone. If that profile was the selected one,
  `profile-selected` is also removed from `~/.orq/config.json`. A profile now
  exists only when it holds an API key, so a login that authenticates with a
  session no longer writes one that authenticates nothing.
  `orq auth list-profiles` output is unchanged. For now, trust that command
  when listing profiles: `orq auth profile list` reads Bartolo's `profiles` map
  alone and can omit a session-only login. A follow-up will make `--profile`
  mean an API key and key sessions by server.
- **Changed:** boolean query parameters are typed flags — `--include-budget`
  instead of `--include-budget=true`. Passing `true`/`false` explicitly still
  works (`--include-budget=false`).
- **Fixed:** `--verbose` redacts secrets at every depth of the config dump, not
  only at the top level.

## [5.3.0](https://github.com/orq-ai/orq-cli/releases/tag/v5.3.0) — 2026-09-02

- **Added:** `orq connect skills --local` installs the skill set into the current
  directory (`./.claude/skills` for Claude Code, `./.agents/skills` for every
  other agent) instead of `$HOME`; `--global` stays the default. A bare
  `orq disconnect skills` removes both scopes and counts local installs made
  from other directories. `orq connect --status`, `--json` and `orq doctor`
  label each skills directory `global` or `local` for the directory you run
  them from. `orq setup` asks the scope question when skills are selected.
- **Changed:** `orq launch` links session skills into the current directory, or
  into `$HOME` when launched from there. Kimi (launcher-owned home) and Windows
  (no session links) are unchanged.
- **Changed:** skills for codex and kimi are written to `~/.agents/skills` only,
  no longer to `~/.codex/skills` and `~/.kimi-code/skills` as well. Both agents
  read the shared directory, and codex listed every orq skill twice. The next
  `orq connect skills` removes the old links. The Linux-only
  `~/.config/agents/skills` directory, which no agent reads, is no longer written.
- **Added:** `orq connect <agent> mcp --local` writes a project config for codex
  (`.codex/config.toml`), opencode (`opencode.json`) and kilo (`kilo.json`)
  instead of warning and writing the machine-wide file. Codex loads its project
  config only for a repository marked trusted in `~/.codex/config.toml`;
  connect prints the line to add.
## [5.2.1](https://github.com/orq-ai/orq-cli/releases/tag/v5.2.1) — 2026-09-01

- **Changed:** `rc` releases are numbered as the stable release they preview.
  The resolver applied a second minor bump on top of the resolved stable target,
  so the rc line drifted a minor further ahead on every minor bump — `5.3.0-rc.5`
  was published while stable was on `5.1.3`, naming a version the stable line
  will never cut. An rc now carries the base of the release it previews.
- **Changed:** a `VERSION` that lags the highest published tag now fails the rc
  release too, not only the stable one. The rc channel used to invent the next
  minor above that tag. Fix `VERSION` and re-run.
- **Fixed:** a run that cuts both channels no longer resolves the two from the
  same `VERSION` and tag set. The rc is resolved last, from the release stable is
  about to cut, so it previews the release after that one — `5.3.0-rc.1` next to
  a `5.2.0` that came from a minor bump, rather than a `5.2.0-rc.1` that races
  the release it names and fails its own floor check depending on which job tags
  first. When the rc's own bump lagged stable's, the rc also resolved *under* the
  release being cut and failed change detection outright, taking the stable
  release down with it.
- **Fixed:** both places that look for the last rc tag — release notes, and the
  change detection that decides whether an rc is worth cutting — walk the commit
  graph instead of sorting version numbers. Sorting assumed rc numbers only ever
  move forward, which is no longer guaranteed: an rc is numbered as the release
  it previews, so a correction to that number can leave higher rc tags behind on
  the line, and notes anchored to one of those would re-report what an earlier rc
  already said.
- **Changed:** `cmd/release-version/` now counts as a release-worthy change on
  both channels. A fix to the resolver used to wait for an unrelated commit
  before it could take effect.

## [5.2.0](https://github.com/orq-ai/orq-cli/releases/tag/v5.2.0) — 2026-09-01

- **Added:** `orq orqi` runs [orqi](https://github.com/orq-ai/orqi), the orq.ai
  assistant in your terminal, and installs it first when it is missing — by
  running the orqi project's own `install.sh`, after asking, or refusing and
  printing the one-liner under `--no-input`. Your prompt and any orqi flags are
  passed straight through, so `orq orqi "why did my agent fail today?"` and
  `orq orqi --version` both reach orqi untouched. orq's own global flags go in
  front of the command word and orqi's behind it, so nothing orqi grows can
  collide with ours: `orq --profile staging orqi "why did it fail?"`.
  `--install` installs or reinstalls and exits without starting a session, and
  the binary lands in `$ORQI_INSTALL_DIR` or `~/.local/bin`. macOS (arm64,
  x86_64) and Linux x86_64 only.

## [5.1.5](https://github.com/orq-ai/orq-cli/releases/tag/v5.1.5) — 2026-09-01

- **Fixed:** the "update available" notice now appears on every human-facing
  run while an update is out, `orq --version` included, instead of only on the
  one run per day that refreshed the check. The 24h cache still bounds how
  often the npm registry is asked; it no longer bounds how often you are told.
  Suppression is unchanged: `ORQ_NO_UPDATE_CHECK`, `CI`, `--json`/`-o`,
  non-terminal output and `orq update` itself stay silent. (RES-1480)

## [5.1.1](https://github.com/orq-ai/orq-cli/releases/tag/v5.1.1) — 2026-08-28

- **Changed:** `orq launch` now follows your login's active workspace. When the
  exported `ORQ_API_KEY` is the key `orq setup` minted and your session has
  since moved to a different workspace (`orq workspace use`), launch uses the
  session's workspace token for that run and says so on stderr, instead of
  silently running against the workspace the key was minted for. Nothing on
  disk changes: the agent's own config, `~/.orq/env` and `credentials.json`
  are untouched. A key you brought yourself, or one whose workspace was never
  recorded, still wins exactly as before — CI and bring-your-own-key setups
  are unaffected.
- **Added:** `orq connect` records which workspace each agent was wired
  against (`agents.<id>` in `~/.orq/credentials.json` — workspace, key id and
  timestamp, no key material). `orq connect --status` shows it in a new
  WORKSPACE column, and `orq doctor` adds an info row naming the workspace an
  agent is pinned to when it differs from the active one, with the exact
  commands to move it. Agents wired by earlier versions have no record and
  show no workspace until the next `orq connect`.
- **Changed:** a failed session-token fetch during `orq launch` only advises
  `orq auth login` when a superseded `ORQ_API_KEY` was set aside for the
  session; on the plain session path the underlying error is reported
  unchanged, since network or server failures are not fixed by re-login.

- **Fixed:** `orq auth list-profiles` now uses the CLI's terminal table renderer
  for its default interactive view, with readable name, server and credential
  columns instead of the dense comma-separated TOON rows. The internal auth
  handler type is omitted from the human table. `--json`, `-o yaml` and
  explicit TOON output keep their structured formats.

## [5.0.0](https://github.com/orq-ai/orq-cli/releases/tag/v5.0.0) — 2026-08-28

- **Fixed (security):** path parameters are URL-escaped and rejected when
  empty. `orq datasets retrieve '../../etc/passwd'` used to be pasted into the
  request path verbatim, so a crafted id could traverse to a different endpoint
  and return data the command was never meant to reach (BACK-2115); it now
  requests `/v2/datasets/..%2F..%2Fetc%2Fpasswd` and 404s. An empty id, which
  previously built a collection URL — `orq agents delete ""` hitting
  `/v2/agents` — now fails client-side before any request. This lands through
  the bartolo generator (0.4.6 to 0.6.0), so it covers every generated command.
- **Changed (breaking):** generated DELETE commands now ask for confirmation
  and refuse to run without `--force` when there is no terminal, matching the
  `orq request DELETE` change below. 40 commands are affected — `orq agents
  delete`, `orq datasets delete`, `orq prompts delete` and the rest. CI jobs
  calling any of them exit non-zero until `--force` is added.

- **Fixed (security):** `~/.orq/credentials.json` is no longer written
  world-readable. On Unix it is now 0600 from the moment the file exists and is
  swapped in by rename, so there is no window in which the key is readable by
  other accounts, and an interrupted write leaves the previous file intact.
  Windows has no equivalent; the file inherits the directory's ACLs there.

  **Check your existing file: `ls -l ~/.orq/credentials.json`.** Earlier
  versions could leave it at 0644 permanently, not just briefly. `orq setup`
  chmodded the file after writing it, but `orq auth add-profile` did not chmod
  at all, so a file created by that command has been world-readable ever since,
  with the key in plaintext. This release does not repair an existing file
  automatically: it keeps whatever mode it has until the next successful save.
  If yours is 0644, run `chmod 600 ~/.orq/credentials.json` (or let
  `orq doctor --fix` do it, below), and treat any key in it as exposed to other
  accounts on that machine.
- **Added:** `orq doctor` runs the manual check the entry above asks for, on
  every run, over `~/.orq` itself, `credentials.json`, `env`, `env.fish`, each
  per-profile file under `sessions/`, and the legacy `session.json`. A finding
  names the path, its mode and the `chmod` that fixes it, plus what to do about
  the credential that leaked: revoke and replace an API key, `orq auth logout`
  for a session file. A symlinked path is judged on its target, since that is
  what the CLI reads, and the finding names that target alongside the path you
  know, so nothing is inspected or repaired off-screen. A clean run says
  nothing at all. Unix only.
- **Added:** `orq doctor --fix` chmods what that check flags — 0600 for files,
  0700 for directories — and reports each path it changed. Without the flag
  doctor still repairs nothing. A chmod that fails is reported as a failure
  naming the path and the error, and the advice stands after a repair: a chmod
  cannot un-expose a credential that was already readable. A `--fix` run that
  failed to repair something now exits `1` — it is an action, and a failed
  action must not report success to a script. This is covered by the existing
  exit-code contract (`1` any failure); nothing else about doctor's exit code
  changed, and a run that only *reports* findings still exits `0`. The check
  is Unix only — Windows ACLs do not map onto the bits it reads. `--fix` is
  accepted on every platform's command surface but rejected with a message on
  Windows, where there is nothing for it to change.
- **Added (security):** `orq setup` warns when the `~/.orq/env` file it is
  about to overwrite was group- or other-accessible. It has always chmodded a
  pre-existing env file to 0600, silently — which erased the only evidence
  doctor's check would have had, on a run started for some unrelated reason.
  The warning carries the same revoke-and-rotate advice doctor gives. Unix
  only.
- **Changed (security):** `orq auth list-profiles` masks stored credentials.
  It previously printed the full API key in plaintext, so keys reached terminal
  scrollback, CI logs and screen recordings. Keys now render as
  `sk-o********wxyz`.
- **Changed (breaking):** `orq auth list-profiles` output moved from a rendered
  ASCII table to the standard response formatter, so it honors `--json`, `-o
  yaml` and the default TOON format like every other command. It previously
  printed the table regardless of `--output-format`. Anything parsing that table
  needs updating; the masking above means the key can no longer be scraped from
  it at all.
- **Changed (breaking):** `orq request DELETE` now asks for confirmation, and
  refuses to run without `--force` when there is no terminal. A CI job doing a
  raw `orq request DELETE ...` exits non-zero until `--force` is added.
- **Changed:** `orq server list` no longer emits a per-entry `override` field;
  a top-level `overridden` replaces it. `orq server current` gains
  `profile_server` and `server_default`.
- **Added:** `orq auth add-profile --api-key-file` reads the key from a file,
  or from stdin with `-`, and its positional `<api-key>` becomes optional. A key
  passed as an argument is visible to every process on the machine through `ps`.
- **Added:** `orq request --force`, which skips the DELETE confirmation above.
- **Added:** the `mcp` capability returns to `orq setup`, `orq connect`,
  `orq disconnect`, `--status` and `--dry-run`, on OAuth. `orq connect claude mcp`
  writes the orq MCP server's URL into the agent's own config and nothing else —
  no key, no header, no bearer variable — and the agent logs in to that server
  itself; each write names the agent's login command. Supported for Claude Code,
  Codex, opencode, Kilo Code and Kimi Code; pi has no MCP support and says so
  rather than reporting a wire. `orq doctor` gains an MCP check group, which
  reports that an entry is present rather than claiming MCP works: the CLI holds
  no token and cannot know. This is the capability v4.13.10 wrote a
  workspace-admin key for, on a credential model that writes no credential.
- **Added:** `--global` and `--local` return to `orq connect` and
  `orq disconnect`, and `orq setup` asks where the MCP entry goes, defaulting to
  global. Only `mcp` has a project scope; a run that names `--local` alongside a
  machine-wide capability says which ones it could not scope rather than
  narrowing them. `--local` from your home directory is refused: `$HOME` is not a
  project, and the `~/.mcp.json` it would produce would follow you into every
  session started from home.
- **Changed:** `orq launch` wires the orq MCP server by default again;
  `--no-mcp` declines. It writes no credential — the agent authenticates by
  OAuth — and it no-ops when `orq connect` has already wired that agent, so a
  session entry cannot shadow the persisted one. MCP tool calls still share the
  free plan's daily request quota with model calls; `--no-mcp` is how you keep
  the quota for model calls.
- **Fixed:** `orq launch` no longer wires opencode or Kilo Code with an `oauth`
  value their config schema rejects. Both type the field as
  `McpOAuthConfig | false`, so the `true` this wrote made opencode refuse the
  whole config document and start with no MCP servers at all — including the
  ones you configured yourself.
- **Changed:** `orq auth logout --disconnect` now removes MCP entries and
  installed skills as well as gateway configuration, matching what a bare
  `orq connect` writes. The consent prompt is unchanged, and the preview lists
  every file before anything is removed.
- **Added:** `orq version`. Prints the CLI version, the orq API version the
  build was generated against, and the install method it was installed through
  (`installer`, `npm`, or `unknown`). `--json` emits `cli`, `api_version` and
  `install_method`. `orq --version` keeps `orq version <semver>` as its first
  line, so anything parsing that line is unaffected, and prints the API line
  under it — a script that reads the whole output rather than the first line
  will now see two lines.
- **Added:** `install.sh --channel rc` (or `ORQ_CLI_CHANNEL=rc`) installs the
  pre-release line instead of the stable one. The default is unchanged.
- **Deprecated:** the `--api-base-url` flag on `orq auth login`, `orq auth
  logout`, `orq whoami`, `orq workspace list`, `orq workspace use` and `orq
  doctor`. The CLI had two names for one value: those six commands took
  `--api-base-url` and rejected `--server`, while every generated command took
  the global `--server` and rejected `--api-base-url`. There is now one name —
  the global `--server <url>` (env: `ORQ_SERVER`), which works on every command,
  including `orq auth login --server https://orq.acme.internal`. Replace
  `--api-base-url <url>` with `--server <url>`; it is the same root URL. The old
  flag still works for one release: it is hidden from help and warns on stderr,
  and it will be removed in a following minor.
- **Changed:** the default host is `https://my.orq.ai`, the `servers[0]` entry
  of the API spec and already the fallback the generated commands used. Auth,
  `whoami`, `workspace` and `doctor` defaulted to `https://api.orq.ai` instead,
  so a run with no session and no override could reach two hosts at once. Both
  names answer the same routes from the same origin, so nothing moves for users
  on either. `orq launch`'s gateway defaults (`/v3/router`, `/v3/anthropic`,
  `/v2/mcp`) hang off that same host, so there is one host literal in the
  binary; they give way to the resolved server whenever it is not orq's own
  service under either of its two names.
- **Changed:** `--server` / `ORQ_SERVER` now reach `orq setup` and `orq launch`,
  and `orq doctor` reports where the host came from (`flag`, `env`, `config`,
  `session`, `default`) from the point the value was decided rather than by
  comparing it against the session. An explicit host also outranks the session
  on `orq setup` and `orq launch`, so `--server` diverts the configs they write
  instead of being overruled by the host the session was authenticated against.
  `setup` and `launch` previously read only `ORQ_API_BASE_URL`, so `--server`
  was silently ignored on both, and a coding agent could be wired to a
  different host than the one the CLI was talking to.
  On `orq launch` the flag goes before the agent name — either side of the
  `launch` word (`orq --server <url> launch claude`, `orq launch --server <url>
  claude`); everything after the agent name is forwarded to the agent.
- **Changed:** a profile now carries its own host and its own credentials, and
  both beat the wider setting. `orq auth login --server <url>` (and `orq setup`)
  bind the host to the profile they authenticate, so `orq --profile acme ...`
  routes to acme's backend with no flag and no session read; that binding
  outranks a host persisted globally with `orq server set`, which stays global.
  An explicitly typed `--profile` also outranks an exported `ORQ_API_KEY`,
  `ORQ_TOKEN` or `ORQ_AUTHORIZATION` — previously a key left in the shell was
  sent to whatever host the named profile resolved, silently. The CLI says on
  stderr when it overrides one. `ORQ_PROFILE` does not do this: env against env
  has no statement of intent to break the tie.
- **Deprecated:** `ORQ_API_BASE_URL`. It still resolves, now as a spelling of
  `ORQ_SERVER`, and prints a warning on stderr; it will be removed in a future
  release. It also reaches the generated API commands for the first time, which
  never honored it. Set `ORQ_SERVER` instead.

- **Changed:** the CLI version no longer tracks the orq API version. See
  [Versioning](#versioning) above. The first decoupled release is `5.0.0` — the
  first number above everything the old `4.12.x`–`4.15.0-rc.x` line ever
  published, so the sequence only ever moves forward and no future release can
  collide with a version npm already holds (npm never allows a version string to
  be reused, and a collision fails the publish mid-release). Nothing about a
  version number tells you the API line any more — `orq version` does.

  **If you installed through npm, this one release needs `npm install -g
  @orq-ai/cli@latest`.** `npm update -g` treats a global install as pinned to a
  caret range of the installed version, so a machine on `4.x` will report itself
  up to date forever rather than crossing into `5.x`. `orq update` and
  `install.sh` are unaffected — both resolve and install an exact version.
- **Changed:** `orq mcp-servers` and `orq mcp-gateways` now appear under **AI
  Gateway** in `orq --help`, where the docs put them. The commands themselves
  shipped in 4.14.0, from that release's orq API schema.
- **Changed:** `orq auth logout` exits non-zero when it fails to remove orq from
  a coding agent. It previously printed the failure and then reported success, so
  a script saw exit 0 while kimi's config still held the key. The `--json`
  payload gains `coding_agents_remove_failed`.
- **Added:** `orq update`. Replaces this binary with the latest published
  release through the install method it was installed with: npm installs get
  `npm install -g @orq-ai/cli@<version>`, install.sh installs re-run install.sh
  with `--version` set to that same version, and it verifies the release's
  published `.sha256` and swaps the binary in atomically. Both install methods
  are given the exact version the check resolved rather than resolving "newest"
  again, so what lands is what was reported — and an rc build updates along the
  rc line instead of being silently moved onto the older stable release. A
  binary that arrived any other way is refused, naming its path and both
  install methods' commands, rather than overwritten. `--check` reports
  current, latest and install method and changes nothing; `--json` carries
  `update_available` for scripts. npm's and the installer's own progress goes to
  stderr, so `--json` stdout stays parseable. A dev build refuses and says to rebuild.
- **Added:** update notice. Once every 24 hours, after a command has finished
  successfully, the CLI compares its own version against the npm dist-tag for
  its release line (`latest`, or `rc` for an rc build) and prints one stderr
  line naming the newer version and the command that installs it: `orq update`,
  or the `install.sh` one-liner when the binary arrived through an install method
  `orq update` cannot act on. The check is skipped entirely, with no network request, when
  `ORQ_NO_UPDATE_CHECK` or `CI` is set, when stdout is not a terminal, when
  `--json`/`-o` asked for a machine format, and for unstamped dev builds. Any
  failure or timeout is silent: the check can never fail a command, and never
  delays one by more than two seconds. The result is cached in
  `~/.orq/update-check.json`.
- **Changed (security):** the key `orq setup` and `orq connect` mint is now
  restricted to gateway permissions instead of every permission in the
  workspace. Keys minted by v4.13.10 carry `permission_mode: "all"`, which
  resolves to the whole capability catalog — including `member`, `billing`,
  `sso`, `group` and `workspace` — and is written in cleartext into coding-agent
  config files. The new key holds the server's router preset — the gateway
  domains plus read-only access to the model list. The exact set is chosen
  server-side by `source: "router"`, not by the CLI, so the dashboard's
  permission list is the source of truth. A call to any platform endpoint is
  refused with `insufficient_scope` (verified against a live key). **Existing keys are not
  changed, and re-running `orq setup` will not replace one** — it reuses whatever
  is saved. To move to a gateway-scoped key today: `orq auth logout`, log in
  again, then `orq setup`. Revoke the old key in the dashboard. A guided path for
  this is not built yet.
- **Changed:** minted keys are now named `orq-cli gateway <hostname>` rather than
  `orq-cli <hostname>`. The dashboard lists every restricted key as `Restricted`
  without saying restricted to what, so the name is the only place the purpose
  shows — and it leaves room for the MCP key that will sit beside it. Existing
  keys keep their old name until they are renewed.
- **Changed:** the minted key is stored as `gateway_key` in `credentials.json`,
  not `api_key`. A stored `api_key` takes precedence over your login for every
  generated command, so a gateway-scoped key there would have started refusing
  `orq prompts list` and friends. Commands now use your login session, and only
  agent configs get the gateway key. Keys you bring yourself via
  `orq login`/`--api-key` still go to `api_key` and still take precedence.
- **Changed:** `orq disconnect` output. The result line now reads
  `orq removed from kimi` rather than `kimi     gateway   removed from <path>`,
  which put the agent where the object of "removed" goes and read as though the
  agent itself had been uninstalled. The path appears once per file: in the
  preview when there is one, on the result line when there is not.
- **Changed:** the surviving-key notice is one line and leads with the fact that
  matters: `not revoked: the key still works. To revoke it: orq api-keys delete
  <id>`. It previously said the key was "untouched — still valid, and still
  saved for the next `orq connect`", mixing a convenience fact about local
  storage with a security one about the server, where the reassuring half is the
  half people read. Disconnect removes the wire; the key stays live in the
  workspace and still works anywhere else it was copied.
- **Added:** `orq auth logout` offers to remove orq from this machine's coding
  agents. Logout clears the credentials but never touched the copies already
  written into agent configs, and kimi's holds the key literally, so signing out
  left a working credential in a file and only printed a line telling you to run
  `orq disconnect` yourself. The offer defaults to **no**, is skipped without a
  TTY, and is suppressed (not auto-accepted) by `--yes`. Pass `--disconnect` to
  opt in from a script.
- **Changed:** logout no longer discards `gateway_key_id` and
  `gateway_key_expires_at`. Neither can authenticate anything, logout does not
  revoke the key server-side, and throwing them away destroyed the only record
  of the live key — so logout could not tell you what to revoke and `orq doctor`
  could not keep counting down to its expiry. The credentials themselves
  (`api_key`, `gateway_key`) are still cleared.
- **Added:** logout now prints `the gateway key is still active — revoke it
  with: orq api-keys delete <id>`, the line `orq disconnect` already showed. The
  more destructive command was the silent one.
- **Changed:** onboarding output is quieter. `orq setup` and `orq connect` no
  longer report the files they wrote (`credentials.json`, `~/.orq/env`, each
  agent's config path), the minted key's id, or the mechanics of which
  credential won and why. Those details moved to where someone looks for them:
  `orq doctor` and `orq connect --status`. Paths still appear inside commands
  you are meant to run, and `orq disconnect` still names every file before it
  removes it.
- **Changed:** the per-agent wiring line now names the gateway rather than the
  agent: `Orq AI Gateway configured for kimi  (137 models available)` in place of
  `kimi  gateway (137 models)  ~/.kimi-code/config.toml`, which read as though
  kimi supplied the gateway. The name matches the one the agent shows in its own
  model list.
- **Removed:** the `orq budgets create` suggestion printed after a mint. It
  carried the key id purely to be copy-pasteable; `orq api-keys list` has the id
  when you need it.
- **Fixed (security):** minting a gateway key now clears any `api_key` left in
  the profile. Versions before the split wrote the minted key to `api_key` with
  a workspace beside it, so an upgraded machine that switched workspace minted a
  new key while the old one survived — and because a stored `api_key` takes
  precedence, every `orq <entity>` command kept authenticating with a
  full-permission key scoped to the workspace you just left.
- **Fixed:** `orq doctor` no longer reports `authenticated: credentials.json`
  when the profile holds only a `gateway_key`. No command authenticates with
  that key, so the row claimed a working login on the one screen whose job is to
  explain why nothing works.
- **Added:** `orq doctor` warns when an agent config holds an older key than the
  one saved. Only kimi stores the credential literally, and a literal copy
  cannot follow a renewal, so an agent left out of the run that renewed kept a
  key that would die on the old expiry date while every row stayed green. Rewire
  with `orq connect kimi`.
- **Fixed:** `orq setup` no longer reports `Setup complete` when an agent was
  skipped rather than wired. Declining the mint, or a workspace with no models
  to offer, left the agent unwired under a green verdict; `setup_complete` is
  now `false` and the exit code is `1`, with the reason in the new `skipped`
  field of each agent result.
- **Fixed:** `orq connect --status` now applies the same two filters as `connect`
  and `disconnect`. `--status tracing` reported "nothing wired" on a wired
  machine, and `--status claude` reported claude as unwired when it has no
  provider config to wire. Both commands now also scope the empty verdict to the
  agents named: `nothing wired for codex` rather than a claim about the machine.
- **Changed:** minted keys now expire after 90 days instead of never. `orq setup`
  replaces one with under 30 days left; run `orq connect` afterwards to rewrite
  the agent configs. The superseded key is **not** revoked
  — it stays valid until its own expiry, so the cutover overlaps and an agent
  config that has not been rewritten yet keeps working. Keys minted before this
  release record no expiry and are never renewed automatically, and no command
  replaces them in place — see the note above.
- **Fixed:** `orq launch` no longer warns about a workspace mismatch on every
  run. Two causes, both introduced by the `gateway_key` split: the check read
  `api_key`, which is now empty, and the session token the CLI injects into
  `ORQ_API_KEY` was being compared against the saved key as though the user had
  exported it. The credential lookup now lives in one place (`auth.SavedAgentKey`)
  that `launch`, `setup` and `doctor` share.
- **Fixed:** `orq launch --mcp` warns again when your login predates MCP scopes.
  The CLI injects the session's own workspace token into `ORQ_API_KEY`, and
  `launch` was treating that as a key you had exported — which left it marked as
  "not from a session", so the scope check could never fire and the MCP server
  rejected the call instead with an unexplained `insufficient_scope`.
- **Fixed:** `orq setup --api-key <key>` is no longer silently overridden. A
  previously minted `gateway_key` outranks `api_key`, so the supplied key was
  used for that run and then ignored by the next `orq connect`. Saving an
  explicit key now clears the minted one.
- **Fixed:** `orq disconnect tracing` reported "nothing wired" on a wired
  machine; it now says tracing is not available yet, like `orq connect` does.
- **Fixed:** `orq connect --status <agent>` no longer reports agents you did not
  ask about, and `orq connect --help` no longer claims it never creates keys —
  an interactive run with no credential offers to mint one.
- **Fixed:** `orq setup --json` names its list `coding_agents`, matching
  `connect` and `disconnect`.
- **Fixed:** `orq auth logout` now clears the exported key from `~/.orq/env`
  (and `env.fish`). That file is written by `orq setup`, and a shell profile
  that sources it kept exporting a live key into every new shell after logout —
  so you were signed out while still authenticated everywhere. The file is
  emptied rather than deleted, because a profile carrying `. ~/.orq/env` would
  then error on every new shell. `--json` gains `env_files_cleared`.
- **Changed:** `orq connect --json` and `orq disconnect --json` name their list
  `coding_agents`, not `agents`. `agents` is orq's own entity — the Agents you
  build and invoke — so the old key made the output read like a listing of
  those. `disconnect`'s `removed` is now a list of capability names rather than
  a `+`-joined string, and the payload carries an `api_key` object naming the
  key that survived. Neither command has shipped, so nothing depends on the old
  shape.
- Added: `orq disconnect` now says that the API key survives — it removes the
  wiring, not the credential — and prints the `orq api-keys delete <id>` command
  that would revoke it. Removing the config used to read as "orq is off this
  machine" while the key stayed valid, saved, and exported.
- **Removed:** the gateway credit check, in `orq doctor` and in `orq setup`. It
  reported a zero balance as a problem, but a zero balance blocks nothing on its
  own: the gateway still serves calls when a provider key (BYOK) is connected,
  when the model is private, when the workspace carries the recently-created
  flag, or when the subscription has not disabled shared-key use — **which is
  the default**. None of those four are readable from the CLI, so the warning
  fired more often on working workspaces than broken ones. A workspace that
  genuinely cannot serve a call says so at the point of use, with a request id
  and a documentation link. **`gateway_funded` is gone from `orq setup --json`**,
  and the `gateway_funding` check is gone from `orq doctor --json`.
- Added: `orq doctor` counts down to the gateway key's expiry, warns under 30
  days, and fails once it has lapsed. Also warns when `ORQ_API_KEY` in your shell
  is the gateway-scoped key, which would make platform commands fail in a shell
  where your login would have worked.
- Added: after minting, `orq setup` prints a ready-to-run `orq budgets create`
  command scoped to the new key. It is a suggestion, never applied: a silent
  spend ceiling would stop an agent mid-task, and budgets are workspace-scoped,
  so non-admin members cannot create one anyway.
- Added: `orq connect` now says when an agent's config holds the key itself
  rather than a reference to `ORQ_API_KEY` — today only Kimi Code, whose TOML
  has no env indirection.
- **Removed (breaking):** MCP and skills support in `orq setup`, `orq connect`
  and `orq disconnect`. The `mcp` capability is no longer accepted, the skills
  option is gone from the capability prompt, and `disconnect` no longer removes
  MCP entries. An entry written by v4.13.10 stays until you delete it by hand —
  remove the `orq` key under `mcpServers` (or `mcp`) in `~/.claude.json`,
  `./.mcp.json`, `~/.kimi-code/mcp.json`, `~/.config/opencode/opencode.json`,
  `~/.config/kilo/kilo.json`, and the `[mcp_servers.orq]` table in codex's
  `config.toml`. `orq launch --mcp` is unaffected: it wires MCP for a single
  session using your login, and writes nothing to disk.
- **Removed (breaking):** `--global` and `--local` on `orq connect` and
  `orq disconnect`. No provider config is project-scoped — every agent reads its
  gateway configuration from one absolute path — so both flags had no effect
  once MCP was removed.
- **Changed:** `orq connect` no longer offers Claude Code, and `--status` no
  longer reports it as unwired. Claude reads its endpoint from the environment
  and has no gateway provider config, so with MCP gone there is nothing to
  write for it — `orq launch claude` is still the way to route it through orq.
  Naming it explicitly still works and explains itself.
- Added: `orq connect --status` — the read-only answer to "what is wired?":
  one line per wired capability with its file, one naming detected-but-unwired
  agents. No prompt, no auth, no writes, exit 0.
- Changed: `orq doctor` no longer warns about agents you simply have not
  connected. Healthy per-agent rows collapse into one `coding_agents` summary
  (`2 of 5 wired: kimi, opencode`); the state that breaks something — wired
  without `ORQ_API_KEY` in the shell — still gets its own warning row.
  `--json` keeps every per-agent row plus the summary.
- Changed: interactive `orq connect` with no saved key offers to log in (or
  mint a key when you are already signed in) and continues, instead of erroring
  after you finished selecting. Declining exits 0 with a hint; non-interactive
  and `--yes` runs keep the error and never create credentials.
- Added: `orq connect [agent...] [capability...]` and `orq disconnect` — wire
  coding agents to orq permanently, and remove exactly what was written.
  Capabilities are positional (`gateway`); no agents named means every
  detected agent, which both verbs ask about before
  acting: naming agents is intent, a bare run is not. Without a TTY they refuse
  rather than guess — name the agents or pass `--yes`. `disconnect` lists the
  files it would touch before asking (default no), takes `--dry-run`, and names
  the pre-orq backup when one exists. `tracing` is reserved vocabulary and says
  so when selected.
- Changed: `orq setup` owns the machine, not the agents. It authenticates,
  mints or reuses the key, and ends by offering to connect detected agents
  (a consent gate, then agent selection). Non-interactive runs
  wire nothing and print `Next: orq connect`. The unreleased
  `setup coding-agents` subcommand and the agent flags (`--coding-agent`,
  `--no-coding-agents`, `--no-mcp`, `--no-gateway`) moved to `connect` or were
  dropped; none of them ever shipped.
- Changed: `orq auth logout` warns when wired agents remain, naming
  `orq disconnect`.
- **Removed (breaking):** `orq setup --agent` and `orq setup --no-agent`, the
  v4.13 spellings, are gone. Use `--coding-agent` and `--no-coding-agents`.
  They were briefly kept as hidden aliases; removing them means a script still
  passing the old name fails at parse time rather than having the flag ignored.
- Added: `orq launch <agent>` — starts claude, codex, opencode, kilo, kimi or
  pi preconfigured to route every model call through the orq AI Router, with
  `--dry-run`, `--model`, and `--mcp` to wire the orq MCP server.
  Per-invocation only: nothing is written to your agent's own configuration.
- **Changed:** `orq launch` runs locally only. `--sandbox`, `--mount-cwd`,
  `--rebuild` and `--local` are gone, along with the Docker image build and the
  "local execution" safety prompt — with no sandbox to switch to, a prompt
  offering one option was a keystroke tax. The names now belong to the agent,
  which fixes a collision: codex's own `--sandbox <mode>` is reachable again.
  Launcher flags are still recognised only before the first agent-owned
  argument, so put them first: `orq launch codex --dry-run --sandbox read-only`.
  Sandboxing returns as its own piece of work.
- **Changed (breaking):** `orq launch --mcp` is opt-in. The orq MCP server used
  to be wired on every launch with `--no-mcp` to decline; it is now off unless
  you pass `--mcp`, and `--no-mcp` is accepted but does nothing. The skills
  plugin follows MCP, so it is off by default too. A wrapper relying on the old
  default gets an agent with no orq tools and no error.
- **Changed:** the API key `orq setup` mints is owned by you, not by a service
  account. Service accounts can only be created by workspace admins, so the old
  behaviour failed for Developer and Researcher members of an Enterprise
  workspace. The consequence worth knowing: a user-owned key is revoked when
  that user leaves the organisation, where a service-account key outlived them.
  Runs with no session, or a session carrying no user record, still mint against
  a service account.
- Added: `orq setup` — signs you in, creates (or reuses) a workspace API key,
  and registers the orq MCP server and gateway provider in the config files of
  the coding agents it detects. Unlike `orq launch`, these writes are
  persistent. It does not ask about projects: API keys are workspace-scoped.
  `pi` is wired gateway only — an `orq` provider merged into its agent
  directory's `models.json` (`$PI_CODING_AGENT_DIR`, or `~/.pi/agent`), reached
  with `pi --model orq/<model>` — because pi has no native MCP.
- Fixed: declining "Create a workspace API key now?" no longer wires the
  session's expiring access token into agent configs. kimi embeds the
  credential literally, so the token landed in `~/.kimi-code/config.toml`,
  worked for under an hour, then failed every prompt with a 401. The provider
  write is now skipped with a warning until a durable key exists.
- Changed: when `ORQ_API_KEY` in the environment points at a different
  workspace than your login, setup says which workspace wins; the note no
  longer appears when both point at the same place. After MCP wiring, setup
  suggests the agent-skills install, and the step-3 agent rows drop the
  scope-note suffix.
- Changed: the API key `orq setup` saves is reused only for the workspace it
  was minted in. Running setup against a different workspace (`--workspace`, or
  the interactive picker) mints a fresh key for it instead of silently wiring
  every agent config to the old one; `orq connect` refuses in that
  situation, since it never creates keys. Keys saved by earlier builds, and keys
  supplied with `--api-key`, carry no workspace record — their provenance is
  unknowable, so they are reused as before rather than refused. `orq setup
  coding-agents --api-key` no longer saves the key it was handed: it is used for
  that run only, leaving the credential every other command authenticates with
  untouched.
- Removed: `orq setup` no longer writes `ORQ_API_KEY` into `./.env`, and the
  `--no-env` flag is gone with it. The key lives in `~/.orq/credentials.json`
  for the CLI and `~/.orq/env` for your agents: configs reference the
  `ORQ_API_KEY` environment variable, which that file exports (kimi is the
  exception — its config carries the key literally). An existing `./.env` keeps working — and keeps taking
  precedence over your login, including after `orq auth logout`, which is the
  behaviour that made writing one a poor default.
  **--json field change:** `orq setup` no longer emits `api_key.env_file`.
- Changed: `orq setup` no longer sends a model call. It used to spend one billed
  completion to prove the gateway answers, which also opened a trace in your
  workspace, for a request you did not make, often as the first thing a new
  account ever saw in Traces. The default model is chosen from the catalogue
  ranking instead, and the first real agent request is the test. `orq doctor`
  reports gateway funding for free.
- Changed: `orq setup` asks about credits only when it is wiring the gateway,
  and only on a deployment with a known dashboard. Choosing "MCP tools only",
  passing `--no-coding-agents`, or running against a self-hosted install now
  says nothing about credits. The balance is irrelevant to all three, and the
  gateway does not meter on-premise deployments at all. The wording states the
  rule rather than asserting a state the CLI cannot read: a zero balance still
  serves calls through a BYOK provider key, a private model, or a subscription
  that has not disabled shared-key use.
- Added: `orq doctor` reports coding-agent wiring per detected agent, and warns
  when an agent is wired but `ORQ_API_KEY` is absent from the current shell —
  the state every agent launched from a terminal older than your last `orq
  setup` is in, and one that looks like a broken install from inside the agent.
  The warning names what actually breaks: for kimi, whose provider config holds
  the key literally, model calls keep working and only the MCP tools fail.
  It also reports gateway funding when a login session is present. Detected but
  unwired is a warning, never a failure, so the exit code stays 0.
  **--json field change:** `checks[]` gains `coding_agent_<id>` entries and,
  with a session, `gateway_funding`.
- **--json field change:** `orq setup` gains `gateway_funded`, a string of
  `funded`, `unfunded` or `unknown`. Not a boolean: "nobody asked" is a normal
  outcome now that the balance is only read when the gateway is wired, and a
  script testing truthiness would read it as "cannot pay". `models_enabled` is
  omitted entirely on runs that never listed the catalogue, rather than
  reported as zero.
- Fixed: `orq setup` no longer ends in an unexplained gateway error on a
  workspace that cannot serve model calls. It says so once, with the links that
  fix it, and still wires everything that works without funding, exiting 0
  because nothing is broken. The "check again" retry prompt is gone with it.
- Fixed: the "connect a provider" link pointed at a page that does not exist.
  Dashboard links are now workspace-scoped.
- Fixed: `orq launch` sends model calls to the gateway the session authenticated
  against, deriving it from the API base. On an on-prem deployment every agent
  except claude wired its MCP server to the customer's host while sending
  prompts and file contents to the public api.orq.ai, using a key that host had
  issued. Explicit `--base-url`, `ORQ_GATEWAY_URL` and the per-agent env vars
  still take precedence.
- Changed: `orq setup` writes every chat model the workspace has enabled into an
  agent's provider config, instead of four hand-picked families, matching what
  `orq launch` already does. It also fills `default_model` when the config has
  none — never replacing one, since agents persist the user's own pick there.
- Changed: `orq setup` makes **no** billed completions. It briefly made five,
  then one; it now makes none at all, for the reasons in the entry above. Model
  selection and gateway verification used to probe separately, and probing
  existed to compensate for selecting from the whole catalogue rather than the
  workspace's enabled set, which is no longer how the default is chosen.
- Added: `orq setup -y/--yes` — answer yes to every confirmation instead of
  being asked. `orq setup` now asks before registering the orq MCP server in an
  agent's config, since that writes into files you own and grants the agent
  read/write access to your workspace; `--yes` is the auto-approve, `--no-mcp`
  the decline, and `--no-input` still never prompts.
- Added: `orq setup --no-mcp` — instrument agents for gateway routing without
  registering the orq MCP server, for anyone who wants their model calls routed
  through orq but does not want the agent reading and writing their workspace.
  `orq setup -i` asks the same question interactively.
- Added: `orq man-pages` output and a `.sha256` published next to every release
  asset, which `install.sh` now verifies.
- Changed: `orq auth logout` also clears the stored API-key profile, not just
  the session. Previously a "logged out" CLI kept authenticating from
  `credentials.json`. **`--json` field change:** the payload gains
  `api_key_profile_cleared`, and in the no-session case `cleared` is now `true`
  when a stored key was removed (it was always `false`).
- Changed: `orq doctor` reports authentication from `ORQ_API_KEY` or
  `credentials.json` instead of reporting "missing" when only those are present.
- Fixed: API-key profiles written by `orq setup` carry an auth type the CLI can
  resolve. Profiles written by earlier builds were unusable — every generated
  command failed with "no authentication handler configured" — and are now
  repaired on read.

### Known gap in the surface gate

`orq launch` sets `DisableFlagParsing` so that agent arguments can be forwarded
without collisions. Global `orq` flags must appear before the agent name; its
launcher-specific flags are parsed by hand at the start of the agent arguments
and therefore do not
appear in `surface.json`, so the CI gate covers the seven `orq launch` command
paths but **not** their flags: renaming or removing `--sandbox`, `--dry-run`,
`--model`, `--mount-cwd`, `--rebuild`, `--mcp`, `--no-skills` or
`--no-fetch-models` will not fail CI. Treat them as covered by the stability
contract anyway and announce changes here by hand, exactly as with `--json`
response field shapes.

- Added: `surface.json` command-surface manifest and CI gate; changes to the
  command tree now fail CI until the manifest is regenerated and reviewed
  (`go run ./cmd/surface-dump -write`).
- Added: CI workflow running build, vet, gofmt, tests, and the surface gate on
  every PR for both modules.
- Added: this changelog and the stability contract above.

## Earlier

Releases before this file existed are documented by their GitHub Releases and
tags only.
