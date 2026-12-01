# Versioning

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

## What moves the version

Every release takes the larger of two answers:

- **What the orq API did** — the CLI moves the same field the orq API version
  moved: their major is our major, their minor our minor, their patch our patch.
  The API is the contract these commands are generated from, so the size of
  their change is the size of ours. A schema republished at the same
  `app_version` contributes nothing above a patch.
- **What our own commits did** — read from their conventional-commit types since
  the last release: a `!` or a `BREAKING CHANGE:` footer earns a major, `feat:` a
  minor, everything else a patch. The type table is in `AGENTS.md`, next to the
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

## Release notes

A PR with a user-visible change writes its notes in a `## Release notes`
section of its description. At release time `scripts/release-notes.py` collects those
sections from every PR merged since the last tag of the same line and puts them
at the top of the GitHub release, under the orq API line and above GitHub's
generated PR list. A release whose PRs left the section empty carries the
generated list alone.

That is why the notes are written per PR: nobody writes release notes at
release time, so they have to exist already. The
[GitHub releases](https://github.com/orq-ai/orq-cli/releases) are the
changelog.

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
API version happened to land. The `surface.json` gate plus the release notes remain the
controls on surface changes, whichever side they originate from.
