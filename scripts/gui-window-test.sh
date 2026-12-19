#!/usr/bin/env bash
# File:          gui-window-test.sh
# Repository:    gopher-rdp
# Path:          scripts/gui-window-test.sh
# Last changed:  2026-12-19
# Summary:       Run the desktop viewer's window tests on a private Xvfb display.
#
# Description:
#   Runs the window tests (Test...Window) in ./display/gui with the gui build tag under
#   xvfb-run. They open a child viewer, a session viewer and the connection form on that
#   private X display, draw into them, and send key, mouse and resize events with xdotool.
#   The form test's connection attempts go to a stand-in that never opens a network
#   connection. The desktop's DISPLAY, WAYLAND_DISPLAY and session bus are removed from
#   the environment, so no window or input reaches the desktop. Needs Go, xvfb-run (with
#   Xvfb and xauth), setxkbmap, xdotool and ImageMagick's import.
#   Run it from any directory; it changes to the repository root.
#
# Usage:         scripts/gui-window-test.sh [go test flags...]
#                Extra flags such as -v or -race go to go test.

set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/gui-window-test.sh [go test flags...]

Run the desktop viewer's window tests (the Test...Window tests in
./display/gui) on a private Xvfb display. Extra flags, such as -v or
-race, go to go test.

Requires: go, xvfb-run (Xvfb, xauth), setxkbmap, xdotool, import (ImageMagick).
EOF
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
esac

missing=()
for tool in go xvfb-run setxkbmap xdotool import; do
	if ! command -v "$tool" >/dev/null 2>&1; then
		missing+=("$tool")
	fi
done
if ((${#missing[@]} > 0)); then
	printf 'gui-window-test.sh: missing required tools: %s\n' "${missing[*]}" >&2
	exit 1
fi
# --auto-display lets Xvfb choose a display whose sockets no other session holds;
# --auto-servernum only checks lock files in /tmp, which a sandbox keeps private.
if ! xvfb_help=$(xvfb-run --help 2>&1) || ! grep -q -- '--auto-display' <<<"$xvfb_help"; then
	printf 'gui-window-test.sh: xvfb-run lacks --auto-display (-d)\n' >&2
	exit 1
fi

cd "$(dirname -- "${BASH_SOURCE[0]}")/.."

# Let the viewer receive Ctrl+Alt+F4 on the private display. Keep the
# keymap when setxkbmap disconnects before the first test window opens.
exec env -u DISPLAY -u WAYLAND_DISPLAY \
	GOPHER_RDP_WINDOW_TEST=1 \
	DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null \
	xvfb-run --auto-display --server-args='-screen 0 1280x800x24 -noreset' \
	sh -c 'setxkbmap -option srvrkeys:none && exec "$@"' sh \
	go test -count=1 -tags gui -run '^Test[A-Za-z]*Window$' "$@" ./display/gui
