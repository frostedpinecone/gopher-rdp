#!/usr/bin/env bash
# File:          kwin-resize-test.sh
# Repository:    gopher-rdp
# Path:          scripts/kwin-resize-test.sh
# Last changed:  2026-12-22
# Summary:       Drag a desktop viewer window's edge in a private KWin, toggle fullscreen and check its size.
#
# Description:
#   Xvfb has no window manager, so the window tests cannot show how a window behaves while
#   KWin resizes it. This starts headless Sway with a virtual pointer, KWin with Xwayland
#   inside it and the viewer inside that, all with a private home, runtime directory and
#   session bus. It drags the right edge by 120 pixels. The window must follow, keep its size
#   after the release, and request that size once. F11 twice must then give the same size
#   back. The viewer is the package's test binary,
#   which runs a session viewer without a server. Logs and a screenshot stay in the folder it
#   prints after a failure. Needs Go, sway, grim, kwin_wayland, Xwayland, dbus-run-session,
#   xdotool, python3 and a GPU render node.
#
# Usage:         scripts/kwin-resize-test.sh

set -euo pipefail

if [[ ${1:-} == --drive ]]; then # runs inside Sway, in the work folder
	work=$PWD
	mkfifo pointer
	python3 -B pointer.py <pointer >pointer.log 2>&1 &
	exec 9>pointer
	for _ in {1..100}; do [[ -s session.env ]] && break; sleep 0.1; done
	display=$(sed -n 's/^DISPLAY=//p' session.env)
	auth=$(sed -n 's/^XAUTHORITY=//p' session.env)
	x() { env -u WAYLAND_DISPLAY DISPLAY="$display" XAUTHORITY="$auth" xdotool "$@"; }
	size() { x getwindowgeometry "$window" | sed -n 's/.*Geometry: //p'; }
	window=
	for _ in {1..80}; do
		window=$(x search --name '^gopher-rdp$' 2>/dev/null | tail -1) || true
		[[ -n $window ]] && break
		sleep 0.1
	done
	sleep 1.5
	eval "$(x getwindowgeometry --shell "$window")"
	echo "before $(size)"
	edge=$((X + WIDTH + 1)) middle=$((Y + HEIGHT / 2))
	# KWin takes the pointer only once it has entered and clicked.
	echo "move $((X + WIDTH / 2)) $middle" >&9
	sleep 0.2
	printf 'press\nrelease\n' >&9
	sleep 0.6
	echo "move $edge $middle" >&9
	sleep 0.4
	echo press >&9
	for step in 20 40 60 80 100 120; do
		sleep 0.1
		echo "move $((edge + step)) $middle" >&9
	done
	sleep 0.1
	echo "dragged $(size)"
	echo release >&9
	sleep 1
	echo "after $(size)"
	x key --window "$window" a # the first key after a click can get lost
	sleep 0.5
	x key --window "$window" F11
	sleep 1.2
	echo "fullscreen $(size)"
	x key --window "$window" F11
	sleep 1.2
	echo "restored $(size)"
	grim "$work/screen.png" || true
	swaymsg -q exit
	exit
fi

case ${1:-} in
-h | --help)
	sed -n 's/^# \{0,1\}//; 6,20p' "$0"
	exit 0
	;;
'') ;;
*)
	echo "usage: scripts/kwin-resize-test.sh" >&2
	exit 2
	;;
esac
for tool in go sway swaymsg grim kwin_wayland Xwayland dbus-run-session xdotool python3; do
	if ! command -v "$tool" >/dev/null; then
		echo "kwin-resize-test.sh: $tool is required" >&2
		exit 1
	fi
done
script=$(realpath "$0")
cd "$(dirname "$script")/.."
package=$PWD/display/gui
work=$(mktemp -d "${TMPDIR:-/tmp}/kwin-resize.XXXXXX")
go test -c -tags gui -o "$work/viewer.test" ./display/gui
mkdir -p "$work/home"
mkdir -m 700 "$work/run"

# A virtual pointer (zwlr_virtual_pointer_v1), as headless Sway has none.
cat >"$work/pointer.py" <<'PY'
import os, socket, struct, sys, time

WIDTH, HEIGHT = 1280, 900
MANAGER = "zwlr_virtual_pointer_manager_v1"
conn = socket.socket(socket.AF_UNIX)
conn.connect(os.path.join(os.environ["XDG_RUNTIME_DIR"], os.environ["WAYLAND_DISPLAY"]))


def request(obj, opcode, body=b""):
    conn.sendall(struct.pack("=IHH", obj, opcode, 8 + len(body)) + body)


request(1, 1, struct.pack("=I", 2))  # wl_display.get_registry as object 2
request(1, 0, struct.pack("=I", 3))  # wl_display.sync as object 3
data, name, done = b"", None, False
while not done:
    data += conn.recv(65536)
    while len(data) >= 8:
        obj, opcode, size = struct.unpack("=IHH", data[:8])
        if len(data) < size:
            break
        body, data = data[8:size], data[size:]
        if obj == 2 and opcode == 0:
            number, length = struct.unpack("=II", body[:8])
            if body[8:7 + length].decode() == MANAGER:
                name = number
        done = done or obj == 3
text = MANAGER.encode() + b"\0"
text = struct.pack("=I", len(text)) + text + b"\0" * (-len(text) % 4)
request(2, 0, struct.pack("=I", name) + text + struct.pack("=II", 1, 4))
request(4, 0, struct.pack("=II", 0, 5))  # create the pointer as object 5
for line in sys.stdin:
    word, *args = line.split()
    now = int(time.monotonic() * 1000) & 0xFFFFFFFF
    if word == "move":
        request(5, 1, struct.pack("=IIIII", now, int(args[0]), int(args[1]), WIDTH, HEIGHT))
    else:
        request(5, 2, struct.pack("=III", now, 0x110, word == "press"))  # BTN_LEFT
    request(5, 4)  # frame
PY

cat >"$work/session" <<EOF
#!/usr/bin/env bash
env >"$work/session.env"
cd "$package"
sleep 60 | env -u WAYLAND_DISPLAY GOPHER_RDP_WINDOW_TEST_SESSION=1 "$work/viewer.test" >"$work/requests" 2>"$work/viewer.log"
EOF
chmod +x "$work/session"
cat >"$work/sway.conf" <<EOF
output HEADLESS-1 resolution 1280x900
default_border none
exec dbus-run-session kwin_wayland --socket wayland-kwitest --wayland-display \$WAYLAND_DISPLAY --width 1280 --height 900 --xwayland "$work/session" >"$work/kwin.log" 2>&1
exec cd "$work" && "$script" --drive >"$work/result" 2>"$work/drive.log"
EOF
env -u DISPLAY -u WAYLAND_DISPLAY -u WAYLAND_SOCKET -u SWAYSOCK -u XAUTHORITY HOME="$work/home" \
	XDG_CONFIG_HOME="$work/home/.config" XDG_CACHE_HOME="$work/home/.cache" XDG_DATA_HOME="$work/home/.local/share" \
	XDG_RUNTIME_DIR="$work/run" DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null \
	WLR_BACKENDS=headless WLR_LIBINPUT_NO_DEVICES=1 \
	timeout -k 2 40 sway -c "$work/sway.conf" >"$work/sway.log" 2>&1 || true

cat "$work/result"
# Message 0x53 is a resize request: its length, then width and height.
requests=$(python3 -B - "$work/requests" <<'PY'
import struct, sys

data, sizes = open(sys.argv[1], "rb").read(), []
while len(data) >= 5:
    size, kind = struct.unpack("<IB", data[:5])
    if kind == 0x53:
        sizes.append("%dx%d" % struct.unpack("<HH", data[5:9]))
    data = data[4 + size:]
print(" ".join(sizes))
PY
)
echo "requested ${requests:-nothing}"
want=$'before 640x400\ndragged 760x400\nafter 760x400\nfullscreen 1280x900\nrestored 760x400'
if [[ $(<"$work/result") != "$want" || $requests != "760x400 1280x900 760x400" ]]; then
	echo "kwin-resize-test.sh: the window did not keep the dragged size, or F11 did not restore it; see $work" >&2
	exit 1
fi
rm -rf "${work:?}"
echo "The window kept the dragged size, also after fullscreen."
