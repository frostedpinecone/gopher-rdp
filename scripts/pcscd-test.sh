#!/usr/bin/env bash
# File:          pcscd-test.sh
# Repository:    gopher-rdp
# Path:          scripts/pcscd-test.sh
# Last changed:  2026-12-19
# Summary:       Run the smart card backend's pcscd tests against a private pcscd.
#
# Description:
#   Starts the installed pcscd as the current user under bubblewrap, with a private /run
#   whose pcscd folder is a new temporary directory, so the daemon's socket lands there
#   and no system pcscd or polkit is involved. Runs the TestPCSCD... tests in
#   ./protocol/rdpdr with GOPHER_RDP_PCSCD_SOCKET set to that socket, then stops the
#   daemon and removes the directory. The private daemon sees no readers. Needs Go,
#   bwrap, timeout and pcscd (looked up in PATH, /usr/sbin and /sbin). Linux only.
#
# Usage:         scripts/pcscd-test.sh [go test flags...]

set -euo pipefail

usage() {
	cat <<'EOF'
Usage: scripts/pcscd-test.sh [go test flags...]

Run the TestPCSCD... tests in ./protocol/rdpdr against a private pcscd
that runs as the current user under bubblewrap. Extra flags, such as -v,
go to go test.

Requires: go, bwrap, timeout, pcscd.
EOF
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
esac

cd "$(dirname -- "${BASH_SOURCE[0]}")/.."

missing=()
for tool in go bwrap timeout; do
	if ! command -v "$tool" >/dev/null 2>&1; then
		missing+=("$tool")
	fi
done
# Debian keeps pcscd in /usr/sbin, which an ordinary user's PATH omits.
pcscd=$(PATH="$PATH:/usr/sbin:/sbin" command -v pcscd || true)
if [[ -z $pcscd ]]; then
	missing+=(pcscd)
fi
if ((${#missing[@]} > 0)); then
	printf 'pcscd-test.sh: missing required tools: %s\n' "${missing[*]}" >&2
	exit 1
fi

dir=$(mktemp -d)
pid=
# Stop the daemon if it started, then remove its directory.
trap 'if [[ -n $pid ]]; then kill "$pid" 2>/dev/null || true; wait "$pid" 2>/dev/null || true; fi; rm -rf -- "${dir:?}"' EXIT

# --die-with-parent stops the daemon even if this script is killed outright.
bwrap --dev-bind / / --tmpfs /run --bind "$dir" /run/pcscd --die-with-parent -- \
	"$pcscd" --foreground --disable-polkit >"$dir/pcscd.log" 2>&1 &
pid=$!

socket="$dir/pcscd.comm"
if ! timeout 10 bash -c 'until [[ -S $1 ]]; do sleep 0.1; done' bash "$socket"; then
	printf 'pcscd-test.sh: pcscd did not create %s\n' "$socket" >&2
	cat -- "$dir/pcscd.log" >&2
	exit 1
fi

status=0
GOPHER_RDP_PCSCD_SOCKET="$socket" go test -count=1 -run '^TestPCSCD' "$@" ./protocol/rdpdr || status=$?
if ((status != 0)); then
	printf 'pcscd-test.sh: pcscd log:\n' >&2
	cat -- "$dir/pcscd.log" >&2
fi
exit "$status"
