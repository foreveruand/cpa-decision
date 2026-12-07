#!/bin/sh

# Install the latest cpa-decision release into ./plugins.
# Run this from the CLIProxyAPI directory (the one containing config.yaml).
# Release builds target Linux amd64 only.

set -eu

# Change this if releases are published from another fork.
repository="foreveruand/cpa-decision"
plugin_name="decision"
plugin_dir="$(pwd)/plugins"
tmp_dir=""
staged_file=""

fail() {
  printf 'cpa-decision: %s\n' "$*" >&2
  exit 1
}

checksum_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    fail "sha256sum or shasum is required to verify the download"
  fi
}

cleanup() {
  if [ -n "$staged_file" ]; then
    rm -f "$staged_file"
  fi
  if [ -n "$tmp_dir" ]; then
    rm -rf "$tmp_dir"
  fi
}

trap cleanup EXIT
trap 'exit 1' HUP INT TERM

command -v curl >/dev/null 2>&1 || fail "curl is required to download the plugin"

case "$(uname -s)" in
  Linux) ;;
  *) fail "unsupported operating system: $(uname -s); release builds target Linux amd64" ;;
esac

case "$(uname -m)" in
  x86_64 | amd64) ;;
  *) fail "unsupported architecture: $(uname -m); release builds target Linux amd64" ;;
esac

latest_release_url="$(
  curl -fsSL --retry 3 --connect-timeout 15 -o /dev/null -w '%{url_effective}' \
    "https://github.com/${repository}/releases/latest"
)" || fail "failed to resolve the latest release"
release_tag="${latest_release_url##*/}"
version="$(
  printf '%s\n' "$release_tag" \
    | awk '/^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$/ {print substr($0, 2)}'
)"
[ -n "$version" ] || fail "latest release has an invalid tag: ${release_tag}"

plugin_file="${plugin_name}-v${version}.so"
download_url="https://github.com/${repository}/releases/download/${release_tag}/${plugin_file}"
checksum_url="${download_url}.sha256"

tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/${plugin_name}.XXXXXX")" || fail "failed to create temporary directory"
archive="${tmp_dir}/${plugin_file}"
checksums="${tmp_dir}/${plugin_file}.sha256"

printf 'Downloading %s...\n' "$plugin_file"
curl -fsSL --retry 3 --connect-timeout 15 -o "$archive" "$download_url" \
  || fail "failed to download: ${download_url}"

curl -fsSL --retry 3 --connect-timeout 15 -o "$checksums" "$checksum_url" \
  || fail "failed to download checksum: ${checksum_url}"

expected_checksum="$(awk -v name="$plugin_file" '$2 == name || $2 == "*" name {print $1; exit}' "$checksums")"
[ -n "$expected_checksum" ] || fail "checksum file does not contain ${plugin_file}"
actual_checksum="$(checksum_file "$archive")"
[ "$actual_checksum" = "$expected_checksum" ] \
  || fail "download checksum mismatch"

[ -s "$archive" ] || fail "downloaded plugin is empty"

mkdir -p "$plugin_dir" || fail "failed to create ${plugin_dir}"
staged_file="${plugin_dir}/.${plugin_file}.tmp.$$"
cp "$archive" "$staged_file" || fail "failed to write to ${plugin_dir}"
chmod 0755 "$staged_file"
mv -f "$staged_file" "${plugin_dir}/${plugin_file}"
staged_file=""

printf 'Installed: %s\n' "${plugin_dir}/${plugin_file}"
printf 'Set plugins.configs.decision.store.version to %s and restart CLIProxyAPI.\n' "$version"
printf 'If config.yaml already pins an older store.version, update it first; otherwise CPA keeps loading the pinned file.\n'
