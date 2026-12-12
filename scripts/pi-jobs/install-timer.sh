#!/bin/sh
# Install the thane jobs timer as a systemd user unit (no sudo for the
# units themselves). Run from anywhere:
#   sh scripts/pi-jobs/install-timer.sh
set -eu

here=$(cd "$(dirname "$0")" && pwd)
units="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
bin="$HOME/.local/bin/thane"

if [ ! -x "$bin" ]; then
  echo "error: $bin not found; install thane first (scripts/install.sh)" >&2
  exit 1
fi
if ! "$bin" jobs list >/dev/null 2>&1; then
  echo "error: no usable jobs file; run: thane jobs init, then edit it" >&2
  "$bin" jobs list >&2 || true
  exit 1
fi

mkdir -p "$units"
cp "$here/thane-jobs.service" "$here/thane-jobs.timer" "$units/"
systemctl --user daemon-reload
systemctl --user enable --now thane-jobs.timer
echo "installed; next run:"
systemctl --user list-timers thane-jobs.timer --no-pager || true

# User timers stop when you log out unless lingering is on.
if command -v loginctl >/dev/null 2>&1; then
  if [ "$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null || echo no)" != "yes" ]; then
    echo
    echo "note: to run while you are logged out, enable lingering once (needs sudo):"
    echo "  sudo loginctl enable-linger $(id -un)"
  fi
fi
