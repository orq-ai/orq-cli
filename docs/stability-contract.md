# Stability contract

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
  field-shape changes are announced in the release notes by hand, not caught automatically.
  Fingerprinting response types per command so the gate covers them too is
  tracked in RES-1133.
- **TOON (the default terminal format) is presentation-only.** It exists for
  human readability and may change rendering between releases without notice.
  The `toon-go` dependency is pinned in `go.mod` and a golden-output test
  (`cli/custom/toon_golden_test.go`) makes any rendering change a deliberate,
  reviewed event rather than a silent one, but it is still not a contract.
- **Unflagged output off a terminal is JSON**, identical to `-o json`, when no
  `-o`, `ORQ_OUTPUT_FORMAT` or `orq default-format` names a format. Scripts
  should still pass `-o json`: only that is covered, and a configured default
  can change what an unflagged call prints.
- **Exit codes:** `0` success, `2` a bad invocation (a usage error: a bad flag
  or value, an unknown command or subcommand, a missing argument or unexpected
  positional arguments, or a destructive command refused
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
- **When the output format is `json`, an error is one JSON object.** Whether
  `json` came from `-o json`, `ORQ_OUTPUT_FORMAT=json`, `orq default-format
  json` or unflagged output off a terminal, a failing command prints nothing on stdout, and the last line of stderr
  is `{"error":{"code":"...","message":"...","fix":"...","docs":"...","request_id":"...","status":401,"retryable":false,"exit_code":1}}`.
  Warnings and notices may come before it, so parse the last line.
  `fix`, `docs`, `request_id` and `status` are omitted when empty. `code` is
  one of the CLI's own values, `usage_error` (a bad invocation, exit `2`),
  `http_<status>` (an API error that named no code) or `error` (anything
  else), or otherwise the API's own error code, such as
  `authentication_required`. `retryable` is true for 429, 5xx, a timeout, a
  refused connection and a connection dropped mid-request. `exit_code` is the
  code the process exits with; for `orq launch` and `orq orqi` that is the
  child's status, and a child that fails on its own adds no error object. A
  declined confirmation exits `0` and prints none. Branch on `code`, `status`,
  `retryable` and `exit_code`; `message` and `fix` are prose and may change.
- **The command surface is tracked in `surface.json`.** CI fails any change to
  commands or flags that is not consciously committed, so the surface cannot
  drift silently under an OpenAPI regeneration. Removing or renaming a command
  or flag is announced in the release notes at least one release before it disappears, and the
  old spelling keeps working, hidden and warning, until then. That notice is
  what costs users their attention, so the removal that follows it is a minor.
  A command or flag that disappears without one is the breaking case, and it is
  what cuts a major.
