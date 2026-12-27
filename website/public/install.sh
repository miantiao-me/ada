#!/bin/sh
# Installs ada from GitHub Releases on Linux and macOS.
#
#   curl -fsSL https://ada.agi.li/install.sh | sh
#
# Environment:
#   ADA_VERSION      version to install, e.g. 0.2.0 (default: the latest release)
#   ADA_INSTALL_DIR  directory for the binary (default: ~/.local/bin)
#   ADA_RELEASES_URL  alternate GitHub-compatible releases base URL
set -eu

REPO="miantiao-me/ada"
DIR="${ADA_INSTALL_DIR:-$HOME/.local/bin}"
case "$DIR" in
  /*) ;;
  *) install_cwd=$(pwd); DIR="${install_cwd%/}/$DIR" ;;
esac

err() { printf 'ada install: %s\n' "$*" >&2; exit 1; }

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  MINGW* | MSYS* | CYGWIN*) err "on Windows, run in PowerShell: irm https://ada.agi.li/install.ps1 | iex" ;;
  *) err "unsupported OS: $(uname -s)" ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=x64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) err "unsupported CPU: $(uname -m)" ;;
esac
if [ "$os" = darwin ] && [ "$arch" = x64 ]; then
  err "there is no Intel macOS build; on an Apple silicon Mac, run this from a native (not Rosetta) terminal"
fi
asset="ada-$os-$arch"

releases="${ADA_RELEASES_URL:-https://github.com/$REPO/releases}"
while [ "${releases%/}" != "$releases" ]; do releases=${releases%/}; done
if [ -n "${ADA_VERSION:-}" ]; then
  base="$releases/download/v${ADA_VERSION#v}"
else
  base="$releases/latest/download"
fi

if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -q -O "$2" "$1"; }
else
  err "needs curl or wget"
fi

tmp=$(mktemp -d)
stage=
cleanup() {
  rm -rf "$tmp"
  if [ -n "$stage" ]; then rm -rf "$stage"; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

fetch "$base/checksums.txt" "$tmp/checksums.txt" || err "download failed: $base/checksums.txt"

checksum() {
  awk -v a="$1" '
    { gsub(/\r/, " ") }
    NF == 2 && ($2 == a || $2 == "*"a) { sum = tolower($1); matches++ }
    END { if (matches > 1) exit 1; print sum }
  ' "$tmp/checksums.txt"
}
verify() {
  if command -v sha256sum >/dev/null 2>&1; then
    got=$(sha256sum "$tmp/$1" | awk '{ print $1 }')
  else
    got=$(shasum -a 256 "$tmp/$1" | awk '{ print $1 }')
  fi
  [ "$got" = "$2" ] || err "checksum mismatch for $1"
}

want=$(checksum "$asset") || err "checksum mismatch for $asset"
[ -n "$want" ] || err "checksums.txt has no entry for $asset"
packed=$(checksum "$asset.gz") || err "checksum mismatch for $asset.gz"
download=$asset
if [ -n "$packed" ] && command -v gzip >/dev/null 2>&1; then
  download=$asset.gz
fi
printf 'Downloading %s\n' "$base/$download"
fetch "$base/$download" "$tmp/$download" || err "download failed: $base/$download"
if [ "$download" != "$asset" ]; then
  verify "$download" "$packed"
  gzip -dc "$tmp/$download" > "$tmp/$asset" || err "cannot decompress $download"
fi
verify "$asset" "$want"

mkdir -p "$DIR"
[ ! -d "$DIR/ada" ] || err "$DIR/ada is a directory"
# Stage on the destination filesystem so the final move is a rename.
stage=$(mktemp -d "$DIR/.ada-install.XXXXXX")
mv "$tmp/$asset" "$stage/$asset"
chmod 755 "$stage/$asset"
mv -f "$stage/$asset" "$DIR/ada"
printf 'Installed %s to %s\n' "$("$DIR/ada" --version 2>/dev/null || echo ada)" "$DIR/ada"

case ":$PATH:" in
  *":$DIR:"*) ;;
  *)
    # Keep the path literal when the user copies this command into a shell.
    quoted_dir=$(printf '%s.' "$DIR" | sed "s/'/'\\\\''/g")
    printf "\n%s is not on your PATH. Add this to your shell profile:\n  export PATH='%s':\"\$PATH\"\n" "$DIR" "${quoted_dir%.}"
    ;;
esac
echo "ada keeps itself up to date (ada update; set \"auto_update\": false in ~/.config/ada/config.json to stop)."
