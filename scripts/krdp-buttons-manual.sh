#!/usr/bin/env bash
# File:          krdp-buttons-manual.sh
# Repository:    gopher-rdp
# Path:          scripts/krdp-buttons-manual.sh
# Last changed:  2026-12-30
# Summary:       Try a real mouse's side buttons through the desktop viewer against a KRDP guest.
#
# Description:
#   Starts the Qt event window of internal/krdptest/session.sh with KWin and KRDP in a
#   disposable container of a trusted local KDE image, with the limits the KRDP button
#   tests use, and opens the built desktop viewer on it in the current desktop session.
#   Press the mouse buttons in the viewer and close its window: the script then prints
#   each press and release the guest's Wayland application received and exits 0 only
#   when Back and Forward both arrived. It separates a mouse or desktop that gives the
#   viewer no side buttons from a server that drops them. Docker publishes the RDP port
#   on a random loopback port with a random password, kept in a private temporary
#   folder that is removed with the container on exit. The guest ends by itself after
#   five minutes. Needs Docker, access to /dev/dri/renderD128, a built viewer and a
#   working H.264 decoder for it.
#
# Usage:         scripts/krdp-buttons-manual.sh IMAGE:TAG
# Env:           GOPHER_RDP_VIEWER - viewer to run (default: bin/linux-<arch>/gopher-rdp)

set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/krdp-buttons-manual.sh IMAGE:TAG

Open the desktop viewer on a disposable KRDP guest from a trusted local KDE
image, so that you can press your mouse's Back and Forward buttons in it.
Click once in the viewer, press each side button, then close the window.
The script prints the presses and releases the guest received.

Exit status: 0 when Back and Forward both arrived, 1 when one is missing
or the guest or viewer failed, 2 for wrong usage.

Environment:
  GOPHER_RDP_VIEWER  viewer to run (default: bin/linux-<arch>/gopher-rdp)
EOF
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
esac
if (($# != 1)) || [[ $1 == -* ]]; then
	usage >&2
	exit 2
fi
image=$1
root=$(cd "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)

case $(uname -m) in
x86_64) arch=amd64 ;;
aarch64) arch=arm64 ;;
*) arch=unknown ;;
esac
viewer=${GOPHER_RDP_VIEWER:-$root/bin/linux-$arch/gopher-rdp}
if [[ ! -x $viewer ]]; then
	echo "krdp-buttons-manual.sh: no viewer at $viewer: run 'just build' or set GOPHER_RDP_VIEWER" >&2
	exit 1
fi
if ! command -v docker >/dev/null 2>&1; then
	echo "krdp-buttons-manual.sh: missing required tool: docker" >&2
	exit 1
fi
# Resolve the exact local tag before giving the image GPU access.
if ! image_id=$(docker image inspect --format '{{.Id}}' "$image" 2>/dev/null) || [[ $image_id != sha256:* ]]; then
	echo "krdp-buttons-manual.sh: no local image tagged $image" >&2
	exit 1
fi

work=$(mktemp -d)
container=
opened=
events=

# Print what arrived on every way out, then remove the guest and the password.
finish() {
	local code=$? event
	trap - EXIT
	if [[ -n $container ]]; then
		events=$(docker logs "$container" 2>/dev/null | sed -n 's/^qml: button //p') || true
		docker rm --force --volumes "$container" >/dev/null 2>&1 || true
	fi
	rm -rf -- "${work:?}"
	if [[ -n $opened ]]; then
		echo
		echo "The guest's application received:"
		if [[ -n $events ]]; then
			while IFS= read -r event; do
				echo "  $event"
			done <<<"$events"
		else
			echo "  no button at all"
		fi
		if [[ $code == 0 ]] && grep -qx 'press Back' <<<"$events" && grep -qx 'press Forward' <<<"$events"; then
			echo "Result: Back and Forward both reached the guest."
		else
			echo "Result: Back or Forward did not reach the guest."
			code=1
		fi
	fi
	exit "$code"
}
trap finish EXIT
trap 'exit 130' INT TERM

umask 077
password=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
session=$(<"$root/internal/krdptest/session.sh")
container=$(RDP_PASSWORD=$password docker run --detach --pull=never --read-only \
	--device=/dev/dri/renderD128:/dev/dri/renderD128:rw \
	--cpus=2 --memory=2g --memory-swap=2g --pids-limit=256 \
	--cap-drop=ALL --security-opt=no-new-privileges \
	--tmpfs=/tmp:rw,nosuid,nodev,size=256m,mode=1777 \
	--tmpfs=/run/openers:rw,nosuid,nodev,exec,size=64k,mode=1777 \
	--env=RDP_PASSWORD --publish=127.0.0.1::3389 --entrypoint=timeout -- "$image_id" \
	300s dbus-run-session bash -c "$session" session.sh buttons)

ready=
for _ in {1..300}; do
	log=$(docker logs "$container" 2>/dev/null) || true
	if grep -qx ready <<<"$log"; then
		ready=1
		break
	fi
	if [[ $(docker inspect --format '{{.State.Status}}' "$container") != running ]]; then
		break
	fi
	sleep 0.1
done
if [[ -z $ready ]]; then
	echo "krdp-buttons-manual.sh: KRDP did not start; its last messages:" >&2
	docker logs --tail 20 "$container" 2>&1 | sed "s/$password/[redacted]/g" >&2 || true
	exit 1
fi
address=$(docker port "$container" 3389/tcp)
if [[ $address != 127.0.0.1:* ]]; then
	echo "krdp-buttons-manual.sh: KRDP is not published on loopback: $address" >&2
	exit 1
fi

printf 'host 127.0.0.1\nport %s\nuser test\npass %s\n' "${address##*:}" "$password" >"$work/guest.conf"
cat <<'EOF'
The viewer shows a white window from the guest. In it:
  1. click once with the left button,
  2. press the mouse's Back button, then its Forward button,
  3. close the viewer's window.
EOF
opened=1
"$viewer" -gui 1024x768 -require-nla -config "$work/guest.conf"
