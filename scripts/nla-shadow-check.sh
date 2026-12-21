#!/usr/bin/env bash
# File:          nla-shadow-check.sh
# Repository:    gopher-rdp
# Path:          scripts/nla-shadow-check.sh
# Last changed:  2026-12-21
# Summary:       Check a gopher-rdp build's NLA sign-in against FreeRDP's shadow server.
#
# Description:
#   Starts FreeRDP's shadow server on 127.0.0.1 with NLA (/sec:nla) and a SAM file holding
#   one disposable account with a random password, on a private Xvfb display. It checks
#   that xfreerdp3 signs in (a control that shows the server works; skipped when xfreerdp3
#   is missing), that the given gopher-rdp build completes the CredSSP handshake and
#   connects with the right password, and that the server rejects a wrong one with
#   STATUS_LOGON_FAILURE. Servers built on FreeRDP's server library, such as KDE's KRDP,
#   sign in this way. The desktop's DISPLAY, WAYLAND_DISPLAY and session bus are removed,
#   and the clients run with a scratch HOME. Both gopher-rdp launches use a private
#   working directory and an explicit empty profile. Needs xvfb-run (with Xvfb and xauth),
#   freerdp-shadow-cli3, winpr-hash3, python3 and ss.
#
# Usage:         scripts/nla-shadow-check.sh [--out DIR] CLIENT
#                CLIENT is a gopher-rdp executable. Logs go to DIR, which must
#                exist (default: a new temporary directory, printed at the end).

set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/nla-shadow-check.sh [--out DIR] CLIENT

Check that the gopher-rdp executable CLIENT signs in with NLA to FreeRDP's
shadow server on 127.0.0.1, on a private Xvfb display, and that a wrong
password is rejected. xfreerdp3, when installed, signs in first as a control.
The client uses an empty profile and ignores local gopher-rdp.conf files.

Options:
  --out DIR   Keep the server and client logs in DIR, which must exist
              (default: a new temporary directory).
  -h, --help  Show this help.

Requires: xvfb-run (Xvfb, xauth), freerdp-shadow-cli3, winpr-hash3, python3, ss.
Exit status: 0 when every check passes, 1 when one fails, 2 for usage errors.
EOF
}

die_usage() {
	printf 'nla-shadow-check.sh: %s\n' "$1" >&2
	usage >&2
	exit 2
}

out=""
client=""
while (($# > 0)); do
	case "$1" in
	-h | --help)
		usage
		exit 0
		;;
	--out)
		(($# >= 2)) || die_usage "--out needs a directory"
		out=$2
		shift 2
		;;
	--)
		shift
		break
		;;
	-*) die_usage "unknown option: $1" ;;
	*) break ;;
	esac
done
(($# == 1)) || die_usage "expected one CLIENT argument"
client=$1

[[ -x $client && -f $client ]] || die_usage "CLIENT is not an executable file: $client"
if [[ -n $out && ! -d $out ]]; then
	die_usage "--out is not a directory: $out"
fi

missing=()
for tool in xvfb-run freerdp-shadow-cli3 winpr-hash3 python3 ss; do
	if ! command -v "$tool" >/dev/null 2>&1; then
		missing+=("$tool")
	fi
done
if ((${#missing[@]} > 0)); then
	printf 'nla-shadow-check.sh: missing required tools: %s\n' "${missing[*]}" >&2
	exit 1
fi

# Re-run this script on a private Xvfb display. --auto-display lets Xvfb choose a
# display whose sockets no other session holds.
if [[ ${NLA_SHADOW_CHECK_DISPLAY:-} != 1 ]]; then
	if ! xvfb_help=$(xvfb-run --help 2>&1) || ! grep -q -- '--auto-display' <<<"$xvfb_help"; then
		printf 'nla-shadow-check.sh: xvfb-run lacks --auto-display (-d)\n' >&2
		exit 1
	fi
	if [[ -z $out ]]; then
		out=$(mktemp -d)
	fi
	client=$(realpath -- "$client")
	out=$(realpath -- "$out")
	rc=0
	env -u DISPLAY -u WAYLAND_DISPLAY NLA_SHADOW_CHECK_DISPLAY=1 \
		xvfb-run --auto-display --server-args='-screen 0 1024x768x24' \
		bash "${BASH_SOURCE[0]}" --out "$out" "$client" || rc=$?
	printf 'logs: %s\n' "$out"
	exit "$rc"
fi

work=$(mktemp -d)
work=$(realpath -- "$work")
server_pid=""
client_pid=""

# listening reports whether something listens on TCP port $port.
listening() {
	local sockets
	sockets=$(ss -ltn) || return 1
	grep -q ":$port " <<<"$sockets"
}

cleanup() {
	if [[ -n $client_pid ]]; then
		kill "$client_pid" 2>/dev/null || true
		wait "$client_pid" 2>/dev/null || true
	fi
	if [[ -n $server_pid ]]; then
		kill "$server_pid" 2>/dev/null || true
		wait "$server_pid" 2>/dev/null || true
	fi
	rm -rf -- "${work:?}"
}
trap cleanup EXIT

mkdir -m 700 "$work/home" "$work/runtime"
export HOME="$work/home" XDG_CONFIG_HOME="$work/home/.config" XDG_CACHE_HOME="$work/home/.cache"
export XDG_DATA_HOME="$work/home/.local/share" XDG_RUNTIME_DIR="$work/runtime"
export DBUS_SESSION_BUS_ADDRESS=unix:path=/dev/null

user=nlacheck
pass="Check-$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
winpr-hash3 -u "$user" -p "$pass" -f sam >"$work/sam"
port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')

freerdp-shadow-cli3 /bind-address:127.0.0.1 "/port:$port" /sec:nla "/sam-file:$work/sam" \
	>"$out/shadow.log" 2>&1 &
server_pid=$!
for _ in $(seq 100); do
	if listening; then
		break
	fi
	if ! kill -0 "$server_pid" 2>/dev/null; then
		printf 'FAIL shadow server exited; see %s/shadow.log\n' "$out" >&2
		exit 1
	fi
	sleep 0.1
done
if ! listening; then
	printf 'FAIL shadow server is not listening on port %s\n' "$port" >&2
	exit 1
fi

failed=0

if command -v xfreerdp3 >/dev/null 2>&1; then
	control_rc=0
	timeout 20 xfreerdp3 "/v:127.0.0.1:$port" "/u:$user" "/p:$pass" /cert:ignore +auth-only \
		>"$out/xfreerdp3.log" 2>&1 || control_rc=$?
	if ((control_rc != 0)); then
		printf 'FAIL xfreerdp3 control (exit %s): the server setup is broken\n' "$control_rc" >&2
		exit 1
	fi
	printf 'PASS xfreerdp3 control signed in\n'
else
	printf 'SKIP xfreerdp3 control: xfreerdp3 is not installed\n'
fi

# Changing HOME alone leaves both of the CLI's profile search paths active.
cd -- "$work" || exit 1
profile=$(mktemp "$work/client.XXXXXXXX")

# run_client PASSWORD LOG starts the client and returns once it has
# connected, exited, or run for 15 seconds, leaving it stopped.
run_client() {
	# Create the log first: the loop below may read it before the
	# background client's redirection has.
	: >"$2"
	"$client" -config "$profile" -host 127.0.0.1 -port "$port" \
		-user "$user" -pass "$1" -log NLA -log-level debug >>"$2" 2>&1 &
	client_pid=$!
	for _ in $(seq 150); do
		if grep -q 'CLI\] Connected' "$2" || ! kill -0 "$client_pid" 2>/dev/null; then
			break
		fi
		sleep 0.1
	done
	kill "$client_pid" 2>/dev/null || true
	wait "$client_pid" 2>/dev/null || true
	client_pid=""
}

run_client "$pass" "$out/client-right-password.log"
if grep -q 'CredSSP handshake complete' "$out/client-right-password.log" &&
	grep -q 'CLI\] Connected' "$out/client-right-password.log"; then
	printf 'PASS gopher-rdp signed in with the right password\n'
else
	printf 'FAIL gopher-rdp did not sign in; see %s/client-right-password.log\n' "$out" >&2
	failed=1
fi

run_client "$pass-wrong" "$out/client-wrong-password.log"
if grep -q 'STATUS_LOGON_FAILURE' "$out/client-wrong-password.log" &&
	! grep -q 'CLI\] Connected' "$out/client-wrong-password.log"; then
	printf 'PASS gopher-rdp was refused with a wrong password\n'
else
	printf 'FAIL wrong password was not refused; see %s/client-wrong-password.log\n' "$out" >&2
	failed=1
fi

if ((failed != 0)); then
	exit 1
fi
