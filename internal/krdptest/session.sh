#!/usr/bin/env bash
# File:          session.sh
# Repository:    gopher-rdp
# Path:          internal/krdptest/session.sh
# Last changed:  2026-12-30
# Summary:       Record mouse buttons in a native Qt window on KRDP's virtual desktop.
#
# Description:
#   krdptest.Start runs this inside a disposable container on its own D-Bus session.
#   Leave the container's standard output for the readiness marker and Qt events.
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
dbus-update-activation-environment WAYLAND_DISPLAY QT_QPA_PLATFORM XDG_CURRENT_DESKTOP DBUS_SYSTEM_BUS_ADDRESS \
	HOME XDG_RUNTIME_DIR XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME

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
QT_QUICK_BACKEND=software /usr/lib/qt6/bin/qml buttons.qml 2>&1 &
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
