#!/usr/bin/env bash
# File:          gui-window-test.sh
# Repository:    gopher-rdp
# Path:          scripts/gui-window-test.sh
# Last changed:  2026-12-24
# Summary:       Run the desktop viewer's window tests on a private Xvfb display.
#
# Description:
#   Runs the window tests (Test...Window) in ./display/gui and ./client with the gui build
#   tag under xvfb-run. They open a child viewer, a session viewer and the connection form on
#   that private X display, draw into them, and send key, mouse and resize events with xdotool.
#   The ones in ./client run the program itself with -gui and stop it with a signal.
#   The form test's connection attempts go to a stand-in that never opens a network
#   connection. With GOPHER_RDP_XRDP=1, as `just test-xrdp` sets, the TestXrdp...Window
#   tests connect the viewer to xrdp containers on loopback, and with GOPHER_RDP_WINDOWS,
#   as `just test-windows` sets, the TestWindows...Window tests to the Windows test VM;
#   their clipboard checks need xclip. The desktop's DISPLAY, WAYLAND_DISPLAY and session
#   bus are removed from the environment, so no window or input reaches the desktop. Needs
#   Go, xvfb-run (with Xvfb and xauth), timeout, setxkbmap, xdotool, ImageMagick's import and
#   libXfixes, which the pointer tests load to read the pointer X shows.
#   The default mode runs go test from the repository root. With --exec, run a
#   test binary in its package directory, as required by go test -exec.
#
# Usage:         scripts/gui-window-test.sh [go test flags...]
#                scripts/gui-window-test.sh --exec TEST_BINARY [arguments...]

set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/gui-window-test.sh [go test flags...]
       scripts/gui-window-test.sh --exec TEST_BINARY [arguments...]

Run the desktop viewer's window tests (the Test...Window tests in
./display/gui and ./client) on a private Xvfb display. Extra flags, such as -v or
-race, go to go test. With --exec, run the supplied test binary in
the current directory on the same kind of private display.

Requires: go, xvfb-run (Xvfb, xauth), timeout, setxkbmap, xdotool, import (ImageMagick).
EOF
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
--exec)
	shift
	if (($# == 0)); then
		usage >&2
		exit 2
	fi
	;;
*)
	cd "$(dirname -- "${BASH_SOURCE[0]}")/.."
	# One package at a time: their windows share the display and its focus.
	set -- go test -count=1 -p 1 -tags gui -run '^Test[A-Za-z]*Window$' "$@" ./display/gui ./client
	;;
esac

missing=()
for tool in go xvfb-run Xvfb xauth timeout setxkbmap xdotool import; do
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

# Some xvfb-run versions still sleep after Xvfb reports its display number.
xvfb_args=(--auto-display --server-args='-screen 0 1280x800x24 -noreset')
if grep -Eq -- '--wait(=|[[:space:]]|$)' <<<"$xvfb_help"; then
	xvfb_args+=(--wait=0)
fi

# A successful keymap change confirms that the private X server is ready
# and lets the viewer receive Ctrl+Alt+F4. Keep it across client exits.
exec env -u DISPLAY -u WAYLAND_DISPLAY -u WAYLAND_SOCKET \
	GOPHER_RDP_WINDOW_TEST=1 \
	DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null \
	xvfb-run "${xvfb_args[@]}" bash -c '
		if [[ ! ${DISPLAY:-} =~ ^:[0-9]+$ ]]; then
			echo "gui-window-test.sh: Xvfb did not provide a local display" >&2
			exit 1
		fi
		if ! timeout 3s setxkbmap -option srvrkeys:none; then
			echo "gui-window-test.sh: cannot configure Xvfb on $DISPLAY" >&2
			exit 1
		fi
		exec "$@"
	' bash "$@"
