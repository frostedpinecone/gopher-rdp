#!/usr/bin/env bash
# File:          webkit-buttons-probe.sh
# Repository:    gopher-rdp
# Path:          scripts/webkit-buttons-probe.sh
# Last changed:  2026-12-30
# Summary:       Print the DOM events WebKitGTK gives a page for the left, Back and Forward buttons.
#
# Description:
#   Opens a blank local page in WebKitGTK's MiniBrowser on a private Xvfb display, presses
#   X11 buttons 1, 8, 9 and 1 again with xdotool, and prints the pointer and mouse events
#   the page saw for each, with their button, buttons and which fields. The left button is
#   the control: the probe fails unless both of its presses arrive as button 0 with the
#   left button held. The viewer page needs button 3 or 4 and a held-button mask to send
#   Back and Forward, so the output shows whether a program that embeds the page in a
#   WebKitGTK view can rely on it for them. Started outside scripts/gui-window-test.sh,
#   the probe runs itself through it, so no click reaches the desktop. MiniBrowser gets a
#   temporary home, no session bus and logging xdg-open stubs, and runs without WebKit's
#   sandbox, which needs that bus: it loads only the probe's own page from a loopback
#   port. Needs what gui-window-test.sh needs, Python 3 and MiniBrowser.
#
# Usage:         scripts/webkit-buttons-probe.sh
# Env:           GOPHER_RDP_MINIBROWSER - MiniBrowser to run
#                (default: /usr/lib/webkit2gtk-4.1/MiniBrowser)

set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/webkit-buttons-probe.sh

Print the DOM events that WebKitGTK's MiniBrowser gives a page for X11
buttons 1 (left), 8 (Back) and 9 (Forward), on a private Xvfb display.

Exit status: 0 when the left button's control events arrived, 1 when they
did not or a tool is missing, 2 for wrong usage.

Environment:
  GOPHER_RDP_MINIBROWSER  MiniBrowser to run
                          (default: /usr/lib/webkit2gtk-4.1/MiniBrowser)
EOF
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
esac
if (($# != 0)); then
	usage >&2
	exit 2
fi
browser=${GOPHER_RDP_MINIBROWSER:-/usr/lib/webkit2gtk-4.1/MiniBrowser}
if [[ ! -x $browser ]]; then
	echo "webkit-buttons-probe.sh: no MiniBrowser at $browser: set GOPHER_RDP_MINIBROWSER" >&2
	exit 1
fi
if ! command -v python3 >/dev/null 2>&1; then
	echo "webkit-buttons-probe.sh: missing required tool: python3" >&2
	exit 1
fi
# Only the launcher's private display may receive the clicks.
if [[ ${GOPHER_RDP_WINDOW_TEST:-} != 1 ]]; then
	exec "$(dirname -- "${BASH_SOURCE[0]}")/gui-window-test.sh" --exec "${BASH_SOURCE[0]}"
fi

work=$(mktemp -d)
server=
viewer=

# Stop only the two processes this run started, then remove its folder.
finish() {
	local code=$?
	trap - EXIT
	if [[ -n $viewer ]]; then kill "$viewer" 2>/dev/null || true; fi
	if [[ -n $server ]]; then kill "$server" 2>/dev/null || true; fi
	wait 2>/dev/null || true
	rm -rf -- "${work:?}"
	exit "$code"
}
trap finish EXIT

mkdir -p "$work/site" "$work/home" "$work/run" "$work/stubs"
chmod 700 "$work/run"
cat >"$work/site/index.html" <<'HTML'
<!doctype html>
<meta charset="utf-8">
<title>probe</title>
<link rel="icon" href="data:,">
<body style="margin:0;background:white;height:100vh">
<script>
function report(text) { fetch("/e/" + encodeURIComponent(text), {cache: "no-store"}); }
for (const type of ["pointerdown", "pointerup", "mousedown", "mouseup", "auxclick", "click"]) {
  document.addEventListener(type, e => report(
    type + " button=" + e.button + " buttons=" + e.buttons + " which=" + e.which));
}
addEventListener("pageshow", () => requestAnimationFrame(() => requestAnimationFrame(
  () => report("loaded"))));
</script>
HTML
cat >"$work/server.py" <<'PY'
"""Serve the probe page and print each event that the page reports."""

import functools
import http.server
import sys
import urllib.parse


class Events(http.server.SimpleHTTPRequestHandler):
    """Serve static files and /e/TEXT, which the page requests per event."""

    def do_GET(self) -> None:
        """Print a reported event or serve a file."""
        if self.path.startswith("/e/"):
            print(urllib.parse.unquote(self.path.removeprefix("/e/")), flush=True)
            self.send_response(204)
            self.end_headers()
            return
        super().do_GET()

    def log_request(self, code: object = "-", size: object = "-") -> None:
        """Leave successful requests out of the diagnostics."""


# Port 0 lets the kernel choose a free loopback port.
server = http.server.ThreadingHTTPServer(
    ("127.0.0.1", 0), functools.partial(Events, directory=sys.argv[1])
)
with open(sys.argv[2], "w", encoding="ascii") as port_file:
    port_file.write(str(server.server_address[1]))
server.serve_forever()
PY
printf '#!/bin/sh\necho called >>"%s/opener.log"\n' "$work" >"$work/stubs/xdg-open"
chmod 700 "$work/stubs/xdg-open"
ln -s xdg-open "$work/stubs/kde-open"
ln -s xdg-open "$work/stubs/kde-open6"
: >"$work/opener.log"
: >"$work/events"

python3 -I -B -u "$work/server.py" "$work/site" "$work/port" >"$work/events" &
server=$!
for _ in {1..50}; do
	[[ -s $work/port ]] && break
	sleep 0.1
done
if [[ ! -s $work/port ]]; then
	echo "webkit-buttons-probe.sh: the page server did not start" >&2
	exit 1
fi
env HOME="$work/home" XDG_CONFIG_HOME="$work/home/.config" XDG_CACHE_HOME="$work/home/.cache" \
	XDG_DATA_HOME="$work/home/.local/share" XDG_RUNTIME_DIR="$work/run" PATH="$work/stubs:$PATH" \
	GDK_BACKEND=x11 GTK_USE_PORTAL=0 WEBKIT_DISABLE_SANDBOX_THIS_IS_DANGEROUS=1 \
	"$browser" "http://127.0.0.1:$(<"$work/port")/" >"$work/browser.log" 2>&1 &
viewer=$!
for _ in {1..300}; do
	grep -qx loaded "$work/events" && break
	kill -0 "$viewer" 2>/dev/null || break
	sleep 0.1
done
window=$(xdotool search --onlyvisible --pid "$viewer" 2>/dev/null | head -n 1) || true
if ! grep -qx loaded "$work/events" || [[ -z $window ]]; then
	echo "webkit-buttons-probe.sh: MiniBrowser showed no page; its last messages:" >&2
	tail -n 5 "$work/browser.log" >&2 || true
	exit 1
fi

seen=$(wc -l <"$work/events")
controls=0
xdotool mousemove --window "$window" 300 300
sleep 0.5
for button in 1 8 9 1; do
	xdotool mousedown "$button"
	sleep 0.15
	xdotool mouseup "$button"
	sleep 0.7
	total=$(wc -l <"$work/events")
	echo "X11 button $button:"
	if ((total > seen)); then
		events=$(sed -n "$((seen + 1)),${total}p" "$work/events")
		while IFS= read -r event; do
			echo "  $event"
		done <<<"$events"
		if [[ $button == 1 ]] && grep -q '^pointerdown button=0 buttons=1 ' <<<"$events"; then
			controls=$((controls + 1))
		fi
	else
		echo "  no event"
	fi
	seen=$total
done
if [[ -s $work/opener.log ]]; then
	echo "webkit-buttons-probe.sh: a click opened a file or address through xdg-open" >&2
	exit 1
fi
if ((controls != 2)); then
	echo "webkit-buttons-probe.sh: the left button's control events did not arrive" >&2
	exit 1
fi
