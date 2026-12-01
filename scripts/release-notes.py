#!/usr/bin/env python3
"""Print the `## Release notes` sections of the PRs merged in a git range.

Called by the release pipeline: `release-notes.py <from>..<to>` reads the
squash-merge subjects in that range (`feat: thing (#123)`), fetches each PR's
description with `gh`, and prints the body of its `## Release notes` section,
oldest PR first. That text goes above GitHub's generated PR list in the release.
A PR without the section, or with an empty one, contributes nothing.
"""

import re
import subprocess
import sys

HEADING = re.compile(r"^##[ \t]+Release notes[ \t]*$", re.IGNORECASE | re.MULTILINE)
PR_REF = re.compile(r"\(#(\d+)\)$")
COMMENT = re.compile(r"<!--.*?-->", re.DOTALL)
EMPTY = {"", "none", "n/a", "-"}


def next_heading(body: str) -> int | None:
    """Offset of the next `# ` or `## ` line, ignoring fenced blocks."""
    fenced = False
    offset = 0
    for line in body.splitlines(keepends=True):
        # A fence inside a list item is indented; a heading never is.
        if line.lstrip().startswith("```"):
            fenced = not fenced
        elif not fenced and re.match(r"##? ", line):
            return offset
        offset += len(line)
    return None


def section(body: str) -> str:
    """The `## Release notes` section of a PR description, or '' if none."""
    body = (body or "").replace("\r\n", "\n")
    match = HEADING.search(body)
    if match is None:
        return ""
    rest = body[match.end():]
    end = next_heading(rest)
    text = COMMENT.sub("", rest[:end]).strip("\n").rstrip()
    return "" if text.strip().lower() in EMPTY else text


def pr_numbers(subjects: list[str]) -> list[int]:
    seen: list[int] = []
    for subject in subjects:
        match = PR_REF.search(subject.strip())
        if match and int(match[1]) not in seen:
            seen.append(int(match[1]))
    return seen


def self_test() -> None:
    body = "## Summary\r\n\r\nstuff\r\n\r\n## Release notes\r\n\r\n- **Added:** x.\r\n\r\n## Test plan\r\n\r\nran it\r\n"
    assert section(body) == "- **Added:** x.", repr(section(body))
    # Runs to the end of the description.
    assert section("## Release notes\n\n- **Fixed:** y.\n") == "- **Fixed:** y."
    # The template's placeholder comment and an explicit "None" mean no notes.
    assert section("## Release notes\n\n<!-- what users see -->\n\n## Test plan\n") == ""
    assert section("## Release notes\n\nNone\n") == ""
    assert section("## Summary\n\nno notes here\n") == ""
    assert section("") == "" and section(None) == ""  # type: ignore[arg-type]
    # A fenced `## ` line does not end the section; a `### ` subheading never does.
    fenced = "## Release notes\n\n- **Added:** a:\n\n  ```md\n## Not a heading\n  ```\n\n### Detail\n\nmore\n\n## Test plan\n"
    got = section(fenced)
    assert "## Not a heading" in got and got.endswith("more"), got
    assert pr_numbers(["feat: a (#12)", "Regenerate CLI for 1.2.3", "fix: b (#7)", "fix: b again (#12)"]) == [12, 7]
    print("ok")


def main() -> None:
    if sys.argv[1:] == ["--self-test"]:
        return self_test()
    if len(sys.argv) != 2:
        raise SystemExit("usage: release-notes.py <from>..<to> | --self-test")
    log = subprocess.run(
        ["git", "log", "--reverse", "--format=%s", sys.argv[1]],
        check=True, capture_output=True, text=True,
    ).stdout
    notes = []
    for number in pr_numbers(log.splitlines()):
        body = subprocess.run(
            ["gh", "pr", "view", str(number), "--json", "body", "--jq", ".body"],
            check=True, capture_output=True, text=True,
        ).stdout
        if text := section(body):
            notes.append(text)
    if notes:
        sys.stdout.write("\n\n".join(notes) + "\n")


if __name__ == "__main__":
    main()
