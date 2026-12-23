#!/usr/bin/env bash
# Syncs the skills tree and the orq-trace, orq-trace-opencode, orq-trace-pi and orq-trace-antigravity plugins from orq-ai/assistant-plugins
# into the CLI for embedding. The result is committed so builds are hermetic.
# Callers: .github/workflows/vendor-skills.yml opens a PR when assistant-plugins
# releases, and CI re-runs it at the committed ref to prove the tree is
# reproducible. Needs git and jq.
set -euo pipefail

REPO="${ORQ_SKILLS_REPO:-https://github.com/orq-ai/assistant-plugins.git}"
REF="${1:?usage: vendor-skills.sh <git-ref>}"
DEST="cli/custom/skills/assets"
TRACE_DEST="cli/custom/launch/assets/orq-trace"
OPENCODE_SESSION_DEST="cli/custom/launch/assets/orq-trace-opencode"
PI_SESSION_DEST="cli/custom/launch/assets/orq-trace-pi"
ANTIGRAVITY_DEST="cli/custom/launch/assets/orq-trace-antigravity"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

git clone --quiet --depth 1 "$REPO" "$tmp/src"
git -C "$tmp/src" fetch --quiet --depth 1 origin "$REF"
git -C "$tmp/src" checkout --quiet FETCH_HEAD
resolved="$(git -C "$tmp/src" rev-parse HEAD)"

# All trees are built and checked under $tmp, then swapped in at the end, so a
# failed run leaves the committed trees untouched.
skills="$tmp/out/skills"
trace="$tmp/out/orq-trace"
opencode_session="$tmp/out/orq-trace-opencode"
pi_session="$tmp/out/orq-trace-pi"
antigravity="$tmp/out/orq-trace-antigravity"
mkdir -p "$skills" "$trace/.claude-plugin" "$opencode_session" "$pi_session" "$antigravity"
cp -R "$tmp/src/skills/." "$skills/"

# Only what the plugin runs: hooks and sources here, the manifest below.
# `orq launch claude --trace` loads it with --plugin-dir for one session, so
# nothing is installed.
for part in hooks src package.json; do
  cp -R "$tmp/src/plugins/trace-hooks/$part" "$trace/"
done
# Since assistant-plugins 3.9.2 the manifest lives only in orq-trace's
# marketplace entry (strict: false). --plugin-dir still needs the file. The
# copy splits it the way Claude Code plugins lay it out: metadata in
# plugin.json, hook registrations in hooks/hooks.json.
trace_entry='[.plugins[] | select(.name == "orq-trace")]
  | if length == 1 and (.[0].hooks | type) == "object"
    then .[0]
    else error("expected one orq-trace entry with hooks, found \(length)") end'
jq -e "$trace_entry | del(.source, .category, .strict, .hooks)" \
  "$tmp/src/.claude-plugin/marketplace.json" > "$trace/.claude-plugin/plugin.json"
jq -e "$trace_entry | {hooks: .hooks}" \
  "$tmp/src/.claude-plugin/marketplace.json" > "$trace/hooks/hooks.json"

# The OpenCode plugin has no manifest and no dependencies: the entry point,
# its sources and package.json are everything `orq launch opencode` loads.
for part in index.js src package.json; do
  cp -R "$tmp/src/plugins/orq-trace-opencode/$part" "$opencode_session/"
done

# The Pi extension has the same layout: pi loads index.js from the directory,
# and `orq launch pi` copies the directory into the session's agent dir.
for part in index.js src package.json; do
  cp -R "$tmp/src/plugins/orq-trace-pi/$part" "$pi_session/"
done

# The Antigravity plugin is copied as a whole into ~/.gemini/config/plugins by
# `orq connect antigravity capture`, so it ships its manifest, hooks and sources.
for part in plugin.json hooks.json hooks src package.json README.md CHANGELOG.md; do
  cp -R "$tmp/src/plugins/orq-trace-antigravity/$part" "$antigravity/"
done

cat > "$skills/SOURCE.json" <<JSON
{"repo": "$REPO", "ref": "$REF", "commit": "$resolved"}
JSON
cat > "$trace/SOURCE.json" <<JSON
{"repo": "$REPO", "ref": "$REF", "commit": "$resolved", "path": "plugins/trace-hooks"}
JSON
cat > "$opencode_session/SOURCE.json" <<JSON
{"repo": "$REPO", "ref": "$REF", "commit": "$resolved", "path": "plugins/orq-trace-opencode"}
JSON
cat > "$pi_session/SOURCE.json" <<JSON
{"repo": "$REPO", "ref": "$REF", "commit": "$resolved", "path": "plugins/orq-trace-pi"}
JSON
cat > "$antigravity/SOURCE.json" <<JSON
{"repo": "$REPO", "ref": "$REF", "commit": "$resolved", "path": "plugins/orq-trace-antigravity"}
JSON

# The CLI embeds every top-level directory as a skill, so each needs a SKILL.md.
for dir in "$skills"/*/; do
  if [ ! -f "$dir/SKILL.md" ]; then
    echo "error: $(basename "$dir") has no SKILL.md, so it is not a skill" >&2
    exit 1
  fi
done

rm -rf "$DEST" "$TRACE_DEST" "$OPENCODE_SESSION_DEST" "$PI_SESSION_DEST" "$ANTIGRAVITY_DEST"
mkdir -p "$(dirname "$DEST")" "$(dirname "$TRACE_DEST")" "$(dirname "$OPENCODE_SESSION_DEST")" "$(dirname "$PI_SESSION_DEST")" "$(dirname "$ANTIGRAVITY_DEST")"
mv "$skills" "$DEST"
mv "$trace" "$TRACE_DEST"
mv "$opencode_session" "$OPENCODE_SESSION_DEST"
mv "$pi_session" "$PI_SESSION_DEST"
mv "$antigravity" "$ANTIGRAVITY_DEST"

# The binary embeds the working tree, but git commits only what it does not
# ignore. A vendored file matching .gitignore would ship without being on main.
ignored="$(git ls-files --others --ignored --exclude-standard -- "$DEST" "$TRACE_DEST" "$OPENCODE_SESSION_DEST" "$PI_SESSION_DEST" "$ANTIGRAVITY_DEST")"
if [ -n "$ignored" ]; then
  printf 'error: vendored files are git-ignored, so they would not be committed:\n%s\n' "$ignored" >&2
  exit 1
fi

echo "vendored the orq-trace plugin"
echo "vendored the orq-trace-opencode plugin"
echo "vendored the orq-trace-pi plugin"
echo "vendored the orq-trace-antigravity plugin"
echo "vendored $(find "$DEST" -maxdepth 1 -mindepth 1 -type d | wc -l | tr -d ' ') skills from $resolved"
