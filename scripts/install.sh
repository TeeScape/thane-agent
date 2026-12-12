#!/bin/sh
# Install thane from a GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/TeeScape/thane-agent/main/scripts/install.sh | sh
#
# It picks the archive for this machine (a Raspberry Pi with a 32-bit OS gets
# the armv7 build), checks it against the release's SHA256SUMS and copies the
# thane binary into BIN_DIR. It does not use sudo and changes nothing else.
#
# Settings (environment variables):
#   THANE_VERSION  release to install, e.g. 0.1.1 (default: the latest)
#   BIN_DIR        where to put thane (default: ~/.local/bin)
#   THANE_TARGET   archive to use, e.g. linux_armv7 (default: detected)

set -eu

REPO="TeeScape/thane-agent"
BIN_DIR="${BIN_DIR:-$HOME/.local/bin}"

say() { printf '%s\n' "$*"; }
die() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }

if command -v curl >/dev/null 2>&1; then
  fetch() { curl -fsSL -o "$2" "$1"; }
  final_url() { curl -fsSLI -o /dev/null -w '%{url_effective}' "$1"; }
elif command -v wget >/dev/null 2>&1; then
  fetch() { wget -q -O "$2" "$1"; }
  final_url() { wget -q -S --spider "$1" 2>&1 | sed -n 's/^ *[Ll]ocation: *//p' | tail -n 1 | tr -d '\r'; }
else
  die "needs curl or wget"
fi

if command -v sha256sum >/dev/null 2>&1; then
  sha_check() { sha256sum -c -; }
elif command -v shasum >/dev/null 2>&1; then
  sha_check() { shasum -a 256 -c -; }
else
  die "needs sha256sum or shasum to check the download"
fi

detect_target() {
  case "$(uname -s)" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "no build for $(uname -s); see https://github.com/$REPO#install" ;;
  esac
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64)
      # A 64-bit kernel can run a 32-bit OS (common on a Raspberry Pi).
      if [ "$os" = linux ] && [ "$(getconf LONG_BIT 2>/dev/null)" = 32 ]; then arch=armv7; else arch=arm64; fi ;;
    armv7l | armv8l) arch=armv7 ;;
    armv6l) die "no build for ARMv6 (Raspberry Pi Zero / 1); build from source with GOARM=6" ;;
    *) die "no build for $(uname -m)" ;;
  esac
  [ "$os" = darwin ] && [ "$arch" = armv7 ] && die "no build for 32-bit macOS"
  printf '%s_%s' "$os" "$arch"
}

target="${THANE_TARGET:-$(detect_target)}"

version="${THANE_VERSION:-}"
version="${version#v}"
if [ -z "$version" ]; then
  url="$(final_url "https://github.com/$REPO/releases/latest")" || die "cannot reach GitHub"
  version="${url##*/v}"
  case "$version" in
    "" | */*) die "cannot find the latest release (got $url)" ;;
  esac
fi

name="thane_${version}_${target}"
base="https://github.com/$REPO/releases/download/v$version"

tmp="$(mktemp -d 2>/dev/null || mktemp -d -t thane)"
trap 'rm -rf "$tmp"' EXIT INT TERM

say "thane $version ($target)"
fetch "$base/$name.tar.gz" "$tmp/$name.tar.gz" || die "download failed: $base/$name.tar.gz"
fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" || die "download failed: $base/SHA256SUMS"

line="$(grep "  $name.tar.gz\$" "$tmp/SHA256SUMS" || true)"
[ -n "$line" ] || die "$name.tar.gz is not listed in SHA256SUMS"
(cd "$tmp" && printf '%s\n' "$line" | sha_check >/dev/null) || die "checksum mismatch for $name.tar.gz"
say "checksum ok"

tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
[ -f "$tmp/$name/thane" ] || die "the archive has no $name/thane"

mkdir -p "$BIN_DIR"
# Copy then rename, so a running thane is never left half-written.
cp "$tmp/$name/thane" "$BIN_DIR/.thane.new"
chmod 0755 "$BIN_DIR/.thane.new"
mv -f "$BIN_DIR/.thane.new" "$BIN_DIR/thane"

got="$("$BIN_DIR/thane" version 2>&1)" || die "installed, but $BIN_DIR/thane does not run: $got"
say "installed $BIN_DIR/thane ($got)"

case ":${PATH}:" in
  *":$BIN_DIR:"*) ;;
  *) say ""
     say "$BIN_DIR is not on your PATH. Add this line to your shell profile:"
     say "  export PATH=\"$BIN_DIR:\$PATH\"" ;;
esac
say "next: thane init && thane doctor"
