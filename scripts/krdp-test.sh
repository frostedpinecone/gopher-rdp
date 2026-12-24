#!/usr/bin/env bash
# File:          krdp-test.sh
# Repository:    gopher-rdp
# Path:          scripts/krdp-test.sh
# Last changed:  2026-12-23
# Summary:       Run the browser page's KRDP tests against a KRDP server in a private KWin session.
#
# Description:
#   Starts KWin without a screen, PipeWire and krdpserver with a private home, runtime
#   directory and session bus, and a video as the moving picture. KRDP listens on 127.0.0.1
#   with a random password and a certificate that is made for the run. The system bus and all
#   sound, camera and Bluetooth devices are turned off for the session, and the desktop's own
#   KRDP server, if one runs, is left alone. The TestKRDPPage tests then open the web
#   viewer's page in headless Chromium and in WebKitGTK's MiniBrowser on Xvfb, and compare
#   it with KWin's screen. Logs stay in the folder it prints after a failure. Needs Go, krdpserver, kwin_wayland, pipewire,
#   wireplumber, dbus-run-session, spectacle, ffplay, openssl, ss, Chromium and a GPU that
#   KWin can render with. GOPHER_RDP_BROWSER can name the Chromium binary and
#   GOPHER_RDP_WEBKIT the MiniBrowser. Without WebKitGTK that test is skipped.
#
#   With --stats it instead runs gopher-rdp -stats with the web and the desktop viewer through a
#   fixed set of actions and prints the received bytes and frame times of each (TestKRDPStats).
#
# Usage:         scripts/krdp-test.sh [--stats] [go test flags for a test binary, such as -test.v]

set -euo pipefail

if [[ ${1:-} == --session ]]; then # runs on the private session bus, in the work folder
	shift
	pipewire >pipewire.log 2>&1 &
	for _ in {1..50}; do [[ -S $XDG_RUNTIME_DIR/pipewire-0 ]] && break; sleep 0.1; done
	wireplumber >wireplumber.log 2>&1 &
	export WAYLAND_DISPLAY=wayland-krdptest QT_QPA_PLATFORM=wayland QT_FORCE_STDERR_LOGGING=1
	env -u WAYLAND_DISPLAY -u QT_QPA_PLATFORM KWIN_SCREENSHOT_NO_PERMISSION_CHECKS=1 KWIN_WAYLAND_NO_PERMISSION_CHECKS=1 \
		kwin_wayland --virtual --width 1280 --height 1024 --no-lockscreen --no-global-shortcuts \
		--socket "$WAYLAND_DISPLAY" >kwin.log 2>&1 &
	for _ in {1..100}; do [[ -S $XDG_RUNTIME_DIR/$WAYLAND_DISPLAY ]] && break; sleep 0.1; done
	dbus-update-activation-environment WAYLAND_DISPLAY QT_QPA_PLATFORM XDG_CURRENT_DESKTOP DBUS_SYSTEM_BUS_ADDRESS
	tests='^TestKRDPPage'
	if [[ -n $GOPHER_RDP_KRDP_BINARY ]]; then
		tests='^TestKRDPStats$' # which plays its own pictures
		sleep 1000 &
	else
		SDL_VIDEODRIVER=wayland SDL_AUDIODRIVER=dummy ffplay -loglevel error -fs -f lavfi \
			-i testsrc2=size=1280x1024:rate=20 >ffplay.log 2>&1 &
	fi
	export GOPHER_RDP_KRDP_PATTERN=$!
	krdpserver --plasma --address 127.0.0.1 --port "$GOPHER_RDP_KRDP_PORT" --username test \
		--password "$GOPHER_RDP_KRDP_PASSWORD" --certificate cert.pem --certificate-key key.pem >krdp.log 2>&1 &
	for _ in {1..150}; do
		[[ -n $(ss -ltnH "sport = :$GOPHER_RDP_KRDP_PORT") ]] && break
		kill -0 $! 2>/dev/null || { echo "krdp-test.sh: krdpserver ended" >&2; exit 1; }
		sleep 0.1
	done
	status=0
	(cd "$GOPHER_RDP_KRDP_PACKAGE" && "$GOPHER_RDP_KRDP_DIR/web.test" -test.run "$tests" -test.timeout 110s "$@") || status=$?
	kill -CONT "$GOPHER_RDP_KRDP_PATTERN" 2>/dev/null || true
	exit "$status"
fi

case ${1:-} in
-h | --help)
	sed -n 's/^# \{0,1\}//; 6,23p' "$0"
	exit 0
	;;
esac
stats=
if [[ ${1:-} == --stats ]]; then
	shift
	stats=1
	set -- -test.v "$@"
fi
browser=${GOPHER_RDP_BROWSER:-$(command -v chromium || command -v chromium-browser || command -v google-chrome || true)}
[[ -n $browser ]] || { echo "krdp-test.sh: set GOPHER_RDP_BROWSER or put chromium on PATH" >&2; exit 1; }
webkit=${GOPHER_RDP_WEBKIT:-/usr/lib/webkit2gtk-4.1/MiniBrowser}
[[ -x $webkit ]] || webkit=
for tool in go krdpserver kwin_wayland pipewire wireplumber dbus-run-session dbus-update-activation-environment \
	spectacle ffplay openssl ss setsid; do
	if ! command -v "$tool" >/dev/null; then
		echo "krdp-test.sh: $tool is required" >&2
		exit 1
	fi
done
script=$(realpath "$0")
cd "$(dirname "$script")/.."
package=$PWD/display/web
work=$(mktemp -d "${TMPDIR:-/tmp}/krdp-test.XXXXXX")
go test -c -o "$work/web.test" ./display/web
binary=
if [[ -n $stats ]]; then
	binary=$work/gopher-rdp
	go build -tags gui -o "$binary" ./client
	fold -s -w 120 docs/*.md | sed -n 1,400p >"$work/text" # to scroll
fi
config=$work/home/.config
mkdir -p "$config/wireplumber/wireplumber.conf.d"
mkdir -m 700 "$work/run"
cat >"$config/wireplumber/wireplumber.conf.d/90-no-devices.conf" <<'CONF'
wireplumber.profiles = {
  main = {
    hardware.audio = disabled
    hardware.bluetooth = disabled
    hardware.video-capture = disabled
    monitor.alsa = disabled
    monitor.alsa-midi = disabled
    monitor.bluez = disabled
    monitor.bluez-midi = disabled
    monitor.libcamera = disabled
    monitor.v4l2 = disabled
  }
}
CONF
openssl req -x509 -newkey rsa:2048 -nodes -keyout "$work/key.pem" -out "$work/cert.pem" -days 2 \
	-subj /CN=krdp-test 2>/dev/null
password=$(openssl rand -hex 12)
port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')

cd "$work"
session=
stop() { # the session's processes share the process group of setsid
	if [[ -n $session ]] && kill -TERM -- "-$session" 2>/dev/null; then
		sleep 1
		kill -KILL -- "-$session" 2>/dev/null || true
	fi
}
trap stop EXIT
env -i PATH="$PATH" LANG=C.UTF-8 HOME="$work/home" XDG_CONFIG_HOME="$config" XDG_CACHE_HOME="$work/home/.cache" \
	XDG_DATA_HOME="$work/home/.local/share" XDG_STATE_HOME="$work/home/.local/state" XDG_RUNTIME_DIR="$work/run" \
	XDG_SESSION_TYPE=wayland XDG_CURRENT_DESKTOP=KDE DBUS_SYSTEM_BUS_ADDRESS=unix:path=/dev/null \
	GOPHER_RDP_BROWSER="$browser" GOPHER_RDP_WEBKIT="$webkit" GOPHER_RDP_SHADOW_OUT="${GOPHER_RDP_SHADOW_OUT:-}" GOPHER_RDP_KRDP_DIR="$work" \
	GOPHER_RDP_KRDP_BINARY="$binary" GOPHER_RDP_KRDP_PACKAGE="$package" GOPHER_RDP_KRDP_PORT="$port" GOPHER_RDP_KRDP_PASSWORD="$password" \
	setsid dbus-run-session bash "$script" --session "$@" 2>session.log &
session=$!
status=0
wait "$session" || status=$?
stop
session=
if ((status)); then
	grep -vE 'portal|dbus-daemon' session.log | tail -5 >&2 || true
	echo "krdp-test.sh: failed; the logs are in $work" >&2
	exit "$status"
fi
rm -rf -- "${work:?}"
