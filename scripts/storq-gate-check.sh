#!/bin/sh
# storq-gate-check.sh <version> [<current>]: install a release the way a Storq
# work unit does at boot and check what the unit would get from it. Runs as
# uid 1000 inside debian:trixie-slim, the storq-exec runtime base (see
# storq-gate.yml). With <current>, the release the storq tag points at now,
# that release's installer first installs <current> and then upgrades it to
# <version>: units run an installer older than the release they fetch.
set -eu

version="${1#v}"
current="${2:-}"
current="${current#v}"
bin=/workspace/.local/bin
tmp=/workspace/.local/.orq-install-tmp
required="orq-cli orq-shared orq-trace-format"

fail() {
  echo "storq gate: $*" >&2
  exit 1
}

case "$(uname -m)" in
  x86_64|amd64) arch=x64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) fail "unsupported architecture $(uname -m)" ;;
esac

release="https://github.com/orq-ai/orq-cli/releases/download"
# --version counts as pinned, which tolerates a missing checksum; the storq
# channel does not, so a release without one must not pass here.
curl -fsSI --proto '=https' --retry 3 "$release/v$version/orq-linux-$arch.sha256" >/dev/null ||
  fail "v$version publishes no orq-linux-$arch.sha256"

installer_release="${current:-$version}"
mkdir -p "$bin" "$tmp" /workspace/.local/installer
cd /workspace/.local/installer
curl -fsSL --proto '=https' --retry 3 -O "$release/v$installer_release/install.sh"
curl -fsSL --proto '=https' --retry 3 -O "$release/v$installer_release/install.sh.sha256"
sha256sum -c install.sh.sha256 >/dev/null || fail "install.sh of v$installer_release does not match its checksum"
cd /

install_release() {
  TMPDIR="$tmp" ORQ_CLI_QUIET=1 sh /workspace/.local/installer/install.sh \
    --version "v$1" --install-dir "$bin" --no-modify-path --no-setup
}

export PATH="$bin:$PATH" ORQ_NO_UPDATE_CHECK=1
if [ -n "$current" ]; then
  install_release "$current"
  echo "ok: installed v$current"
fi
install_release "$version"

[ "$(command -v orq)" = "$bin/orq" ] || fail "orq on PATH is $(command -v orq), not $bin/orq"
[ ! -e "$bin/orq.previous" ] || fail "the upgrade left orq.previous behind"
# Captured, not piped: sh has no pipefail.
reported="$(orq --version)" || fail "orq --version failed"
reported="$(printf '%s\n' "$reported" | head -n 1 | awk '{print $NF}')"
[ "$reported" = "$version" ] || fail "orq --version reports $reported, expected $version"
echo "ok: orq $reported runs from $bin, installed by the v$installer_release installer"

scratch="$(mktemp -d)"
mkdir "$scratch/home" "$scratch/project"
(cd "$scratch/project" && HOME="$scratch/home" ORQ_CREDENTIAL_STORE=file orq connect pi skills --local >/dev/null) ||
  fail "orq connect pi skills --local failed"
for skill in $required; do
  [ -s "$scratch/project/.agents/skills/$skill/SKILL.md" ] || fail "$skill/SKILL.md is missing"
done
echo "ok: skills extracted, including $required"
