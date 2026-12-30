#!/usr/bin/env bash
# File:          session.sh
# Repository:    gopher-rdp
# Path:          internal/krdptest/session.sh
# Last changed:  2026-12-30
# Summary:       Check mouse events or Dolphin and Firefox history on KRDP's virtual desktop.
#
# Description:
#   krdptest.Start runs this inside a disposable container on its own D-Bus session.
#   Its argument selects the Qt event window (buttons), a file manager (dolphin) or a
#   browser with two local pages served by Python 3 (firefox).
#   Leave standard output for the readiness marker, Qt events and folder or page changes.
#   Docker publishes only the RDP port, on a random port on the host's loopback interface.

set -euo pipefail

if [[ $EUID == 0 || -z ${RDP_PASSWORD:-} ]]; then
	echo "KRDP tests need a non-root image user and a temporary password" >&2
	exit 1
fi
umask 077
export LANG=C.UTF-8 HOME=/tmp/home XDG_RUNTIME_DIR=/tmp/run XDG_CURRENT_DESKTOP=KDE XDG_SESSION_TYPE=wayland
export XDG_DATA_HOME=$HOME/.local/share XDG_STATE_HOME=$HOME/.local/state
export XDG_CONFIG_HOME=$HOME/.config XDG_CACHE_HOME=$HOME/.cache
export DBUS_SYSTEM_BUS_ADDRESS=unix:path=/dev/null LP_NUM_THREADS=2
mkdir -m 700 "$HOME" "$XDG_RUNTIME_DIR"
cd "$HOME"
export PATH="/run/openers:$PATH"
cat >/run/openers/xdg-open <<'STUB'
#!/bin/sh
echo called >>"$HOME/opener.log"
STUB
chmod 700 /run/openers/xdg-open
ln -s xdg-open /run/openers/kde-open
ln -s xdg-open /run/openers/kde-open6
for opener in xdg-open kde-open kde-open6; do
	[[ $(command -v "$opener") == "/run/openers/$opener" ]]
	"$opener"
done
[[ $(wc -l <opener.log) == 3 ]]
openssl req -x509 -newkey rsa:2048 -nodes -keyout key.pem -out cert.pem -days 1 \
	-subj /CN=krdp-test 2>/dev/null

wait_socket() {
	for _ in {1..100}; do
		[[ -S $XDG_RUNTIME_DIR/$1 ]] && return 0
		kill -0 "$2" || break
		sleep 0.1
	done
	echo "No socket for $1" >&2
	return 1
}

pipewire >&2 &
wait_socket pipewire-0 "$!"
wireplumber >&2 &
KWIN_WAYLAND_NO_PERMISSION_CHECKS=1 kwin_wayland --virtual --width 1024 --height 768 \
	--no-lockscreen --no-global-shortcuts --socket wayland-test >&2 &
wait_socket wayland-test "$!"
export WAYLAND_DISPLAY=wayland-test QT_QPA_PLATFORM=wayland QT_FORCE_STDERR_LOGGING=1
dbus-update-activation-environment WAYLAND_DISPLAY QT_QPA_PLATFORM XDG_CURRENT_DESKTOP DBUS_SYSTEM_BUS_ADDRESS PATH \
	HOME XDG_RUNTIME_DIR XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME

run_buttons() {
	cat >buttons.qml <<'QML'
import QtQuick
import QtQuick.Window

Window {
    visible: true
    visibility: Window.FullScreen
    color: "white"
    MouseArea {
        anchors.fill: parent
        acceptedButtons: Qt.AllButtons
        hoverEnabled: true
        onPositionChanged: mouse => {
            if (Math.abs(mouse.x - 200) < 3 && Math.abs(mouse.y - 150) < 3)
                console.log("target")
        }
        function label(button) {
            switch (button) {
            case Qt.LeftButton: return "Left"
            case Qt.BackButton: return "Back"
            case Qt.ForwardButton: return "Forward"
            case Qt.RightButton: return "Right"
            default: return String(button)
            }
        }
        onPressed: mouse => console.log("button press", label(mouse.button))
        onReleased: mouse => console.log("button release", label(mouse.button))
    }
}
QML
	QT_QUICK_BACKEND=software exec /usr/lib/qt6/bin/qml buttons.qml 2>&1
}

dolphin_query() {
	qdbus6 "org.kde.dolphin-$dolphin_pid" /dolphin/Dolphin_1 "$@"
}

# Dolphin can keep the trailing slash after Go Up, even when it did
# not keep one for the folder passed on its command line.
folder_open() {
	local result
	result=$(dolphin_query org.kde.dolphin.MainWindow.isUrlOpen "file://$HOME/$1") || return 1
	if [[ $result == false ]]; then
		dolphin_query org.kde.dolphin.MainWindow.isUrlOpen "file://$HOME/$1/"
	else
		echo "$result"
	fi
}

# Require the previous folder to disappear too. Opening a second tab
# must not satisfy a history check in the first one.
wait_folder() {
	local expected=$1 other=$2
	for _ in {1..150}; do
		kill -0 "$dolphin_pid"
		if [[ $(folder_open "$expected" 2>/dev/null) == true && $(folder_open "$other") == false ]]; then
			return
		fi
		sleep 0.1
	done
	echo "Dolphin did not show $expected alone" >&2
	return 1
}

run_dolphin() {
	mkdir -p parent/child
	dolphin --new-window "$HOME/parent/child" >&2 &
	dolphin_pid=$!
	wait_folder parent/child parent
	dolphin_query org.qtproject.Qt.QWidget.showMaximized
	# Seed history without using the buttons under test.
	[[ $(dolphin_query org.kde.KMainWindow.activateAction go_up) == true ]]
	wait_folder parent parent/child
	echo "Dolphin ready in parent"
	wait_folder parent/child parent
	echo "Dolphin Back to child"
	wait_folder parent parent/child
	echo "Dolphin Forward to parent"
	wait "$dolphin_pid"
}

# Each page reports itself once Firefox has painted it, also when Back or
# Forward restores it from memory without a new request.
write_page() {
	cat >"site/$1.html" <<HTML
<!doctype html>
<meta charset="utf-8">
<title>$1</title>
<body style="margin:0;background:white">
$2
<script>
addEventListener("pageshow", () => requestAnimationFrame(() => requestAnimationFrame(
	() => fetch("/shown/$1", {cache: "no-store"}))));
</script>
HTML
}

# Fail on any other page, such as one that Back skipped to.
expect_page() {
	local shown
	if ! IFS= read -r -t 30 shown <&"${pages[0]}"; then
		echo "Firefox showed no page while waiting for $1" >&2
		return 1
	fi
	if [[ $shown != "$1" ]]; then
		echo "Firefox showed $shown, not $1" >&2
		return 1
	fi
}

run_firefox() {
	mkdir site profile
	# Firefox skips history entries without user interaction, so the
	# viewer opens the second page by clicking this page-sized link.
	write_page first '<a href="second.html" style="position:fixed;inset:0"></a>'
	write_page second ''
	cat >pages.py <<'PY'
"""Serve the two test pages and print the name of each page shown."""

import functools
import http.server


class Pages(http.server.SimpleHTTPRequestHandler):
    """Serve static files and /shown/NAME, which a painted page requests."""

    def do_GET(self) -> None:
        """Print the name of a shown page or serve a file."""
        if self.path.startswith("/shown/"):
            print(self.path.removeprefix("/shown/"), flush=True)
            self.send_response(204)
            self.end_headers()
            return
        super().do_GET()

    def log_request(self, code: object = "-", size: object = "-") -> None:
        """Leave successful requests out of the diagnostics."""


# Port 8000 on loopback is private to the container.
http.server.ThreadingHTTPServer(
    ("127.0.0.1", 8000), functools.partial(Pages, directory="site")
).serve_forever()
PY
	# A dead proxy keeps Firefox's own services off the network. Loopback
	# addresses bypass it.
	cat >profile/user.js <<'PREFS'
user_pref("network.proxy.type", 1);
user_pref("network.proxy.http", "127.0.0.1");
user_pref("network.proxy.http_port", 9);
user_pref("network.proxy.ssl", "127.0.0.1");
user_pref("network.proxy.ssl_port", 9);
user_pref("network.trr.mode", 5);
user_pref("browser.aboutwelcome.enabled", false);
user_pref("browser.preonboarding.enabled", false);
user_pref("termsofuse.bypassNotification", true);
user_pref("browser.shell.checkDefaultBrowser", false);
user_pref("browser.startup.homepage_override.mstone", "ignore");
user_pref("startup.homepage_welcome_url", "");
user_pref("startup.homepage_welcome_url.additional", "");
user_pref("datareporting.policy.dataSubmissionEnabled", false);
user_pref("datareporting.policy.dataSubmissionPolicyBypassNotification", true);
user_pref("browser.cache.disk.enable", false);
user_pref("widget.use-xdg-desktop-portal.settings", 0);
user_pref("widget.use-xdg-desktop-portal.file-picker", 0);
user_pref("widget.use-xdg-desktop-portal.mime-handler", 0);
user_pref("widget.use-xdg-desktop-portal.open-uri", 0);
PREFS
	coproc pages { exec python3 -u pages.py; }
	for _ in {1..50}; do
		[[ -n $(ss -ltnH 'sport = :8000') ]] && break
		sleep 0.1
	done
	if [[ -z $(ss -ltnH 'sport = :8000') ]]; then
		echo "The page server did not listen on port 8000" >&2
		return 1
	fi
	MOZ_ENABLE_WAYLAND=1 firefox --no-remote --profile "$HOME/profile" \
		http://127.0.0.1:8000/first.html >&2 &
	firefox_pid=$!
	expect_page first
	echo "Firefox ready on first"
	expect_page second
	echo "Firefox opened second"
	expect_page first
	echo "Firefox Back to first"
	expect_page second
	echo "Firefox Forward to second"
	wait "$firefox_pid"
}

case "$1" in
buttons) run_buttons & ;;
dolphin) run_dolphin & ;;
firefox) run_firefox & ;;
*) echo "Unknown test window" >&2; exit 1 ;;
esac
window=$!
krdpserver --plasma --address 0.0.0.0 --port 3389 --username test --password "$RDP_PASSWORD" \
	--certificate "$HOME/cert.pem" --certificate-key "$HOME/key.pem" >&2 &
server=$!
for _ in {1..150}; do
	kill -0 "$window"
	kill -0 "$server"
	listener=$(ss -ltnH 'sport = :3389')
	if [[ -n $listener ]]; then
		echo ready
		wait -n "$server" "$window" || echo "KRDP or the test window exited with $?" >&2
		exit 1
	fi
	sleep 0.1
done
echo "KRDP did not listen on port 3389" >&2
exit 1
