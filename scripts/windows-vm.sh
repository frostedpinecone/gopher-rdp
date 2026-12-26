#!/usr/bin/env bash
# File:          windows-vm.sh
# Repository:    gopher-rdp
# Path:          scripts/windows-vm.sh
# Last changed:  2026-12-25
# Summary:       Install, start and stop the Windows 11 test VM that the live tests sign in to.
#
# Description:
#   Runs the third-party dockurr/windows image, pinned by digest, in a Docker container
#   named gopher-rdp-windows. On first use the image downloads Microsoft's Windows 11
#   Enterprise evaluation (about 8 GB, valid for 90 days) and installs it unattended in a
#   QEMU/KVM virtual machine, with a local account, Remote Desktop on and the setup script
#   internal/wintest/oem/install.bat. Using the evaluation means accepting Microsoft's
#   evaluation terms. The VM's folder holds the disk (storage/, up to 64 GB), a folder that
#   Windows sees as drive Z: (shared/), and windows.conf, a private gopher-rdp profile with
#   the account's generated password; an existing profile is never overwritten. RDP and the
#   image's web console are published on 127.0.0.1 only. The container gets /dev/kvm,
#   /dev/net/tun and NET_ADMIN, and is capped at the VM's memory plus 2 GiB and its CPUs.
#   Needs docker, usable by the calling account, and KVM. save copies the stopped VM's
#   disk to storage.saved/ in its folder, replacing an earlier copy, and restore replaces
#   the disk with that copy, which discards what Windows wrote since. Nothing else here
#   deletes the VM: remove its folder by hand once the container is stopped.
#
# Usage:         scripts/windows-vm.sh [--dir DIR] up [--wait SECONDS | --no-wait]
#                scripts/windows-vm.sh [--dir DIR] status | stop | save | restore
# Env:           GOPHER_RDP_WINDOWS_DIR - the VM's folder (default: ~/VMs/gopher-rdp-windows)
#                GOPHER_RDP_WINDOWS_PORT - loopback port for RDP, used when the profile is
#                  created (default: 13389)
#                GOPHER_RDP_WINDOWS_CONSOLE_PORT - loopback port of the web console (default: 18006)
#                GOPHER_RDP_WINDOWS_RAM_GB - the VM's memory in GiB (default: 6)
#                GOPHER_RDP_WINDOWS_CPUS - the VM's CPUs (default: 4)

set -euo pipefail

image='dockurr/windows:6.06@sha256:16fd7c39a3e48bb946d29c59dc6015942e5b900a1fa5d7e5552053bfc48ee2ea'
name=gopher-rdp-windows
account=rdptest
marker=gopher-rdp-installed.txt

usage() {
	cat <<'EOF'
Usage: scripts/windows-vm.sh [--dir DIR] COMMAND

Run the Windows 11 test VM that the live tests sign in to: the dockurr/windows
image in a Docker container named gopher-rdp-windows, with RDP on a loopback
port and a private gopher-rdp profile, windows.conf, in the VM's folder.

Commands:
  up [--wait SECONDS | --no-wait]
          Start the VM and wait until Windows answers on its RDP port. The first
          start downloads the Windows 11 Enterprise evaluation (about 8 GB)
          and installs it. Waits 2 hours for an install and 10 minutes for a
          start unless --wait gives another limit.
  status  Print the VM's state. Exits 0 when Windows answers on its RDP port
          and 1 when it does not.
  stop    Shut Windows down and stop the container.
  save    Copy the stopped VM's disk to storage.saved in its folder, in place
          of an earlier copy.
  restore Replace the stopped VM's disk with the saved copy. This discards
          everything Windows wrote since the save.

Options:
  --dir DIR   The VM's folder (default: $GOPHER_RDP_WINDOWS_DIR, or
              ~/VMs/gopher-rdp-windows).
  -h, --help  Show this help.

Environment:
  GOPHER_RDP_WINDOWS_PORT          Loopback port for RDP, used when the profile
                                   is created (default: 13389).
  GOPHER_RDP_WINDOWS_CONSOLE_PORT  Loopback port of the web console (default: 18006).
  GOPHER_RDP_WINDOWS_RAM_GB        The VM's memory in GiB (default: 6).
  GOPHER_RDP_WINDOWS_CPUS          The VM's CPUs (default: 4).

Exit status: 0 on success, 1 on failure, 2 on a usage error.
EOF
}

say() { printf 'windows-vm: %s\n' "$*" >&2; }

die() {
	say "$*"
	exit 1
}

usage_error() {
	say "$*"
	say "try: scripts/windows-vm.sh --help"
	exit 2
}

# whole_number NAME VALUE: fail unless VALUE is a positive whole number.
whole_number() {
	[[ $2 =~ ^[1-9][0-9]*$ ]] || usage_error "$1 must be a positive whole number, not '$2'"
}

# profile_value KEY: print the value of the profile's first "KEY value" line.
profile_value() {
	awk -v key="$1" '$1 == key { print $2; found = 1; exit } END { exit !found }' "$profile"
}

# container_state: print the container's state, or nothing when there is none.
container_state() {
	docker container inspect --format '{{.State.Status}}' "$name" 2>/dev/null || true
}

# rdp_answers PORT: succeed when an X.224 Connection Request to the loopback port gets a
# Connection Confirm. Docker's proxy accepts connections before Windows listens, and
# resets them, so an open port alone says nothing.
rdp_answers() {
	local reply request='\x03\x00\x00\x13\x0e\xe0\x00\x00\x00\x00\x00\x01\x00\x08\x00\x03\x00\x00\x00'
	reply=$(timeout 5 bash -c "exec 3<>/dev/tcp/127.0.0.1/$1 && printf '$request' >&3 && head -c 6 <&3 | od -An -tx1" \
		2>/dev/null) || return 1
	[[ ${reply//[[:space:]]/} == 0300??????d0 ]]
}

# prepare: create the VM's folder, its profile with a new password, and the setup
# script's copy, leaving whatever already exists as it is.
prepare() {
	local setup=$repo/internal/wintest/oem/install.bat secret
	[[ -f $setup ]] || die "missing $setup"
	if [[ ! -d $dir ]]; then
		mkdir -p -- "$(dirname -- "$dir")"
		mkdir -m 700 -- "$dir"
	fi
	mkdir -p -- "$dir/storage" "$dir/shared" "$dir/oem"
	if [[ ! -e $profile ]]; then
		secret=$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')
		[[ ${#secret} == 24 ]] || die "could not generate a password"
		# Gr9 gives the password an upper-case letter, a lower-case one and a digit.
		(
			umask 077
			set -o noclobber
			printf '# gopher-rdp profile of the Windows test VM, written by scripts/windows-vm.sh.\nhost 127.0.0.1\nport %s\nuser %s\npass Gr9%s\n' \
				"$rdp_port" "$account" "$secret" >"$profile"
		) || die "could not write $profile"
		say "wrote the profile $profile"
	fi
	if [[ ! -e $dir/oem/install.bat ]]; then
		cp -- "$setup" "$dir/oem/install.bat"
	fi
}

# start_container: run the image with the profile's port and password.
start_container() {
	local port pass limit=$((ram + 2))g
	port=$(profile_value port) || die "$profile has no port line"
	pass=$(profile_value pass) || die "$profile has no pass line"
	PASSWORD=$pass docker run --detach --name "$name" \
		--memory "$limit" --memory-swap "$limit" --cpus "$cpus" \
		--device /dev/kvm --device /dev/net/tun --cap-add NET_ADMIN \
		--env VERSION=11e --env "RAM_SIZE=${ram}G" --env "CPU_CORES=$cpus" --env DISK_SIZE=64G \
		--env "USERNAME=$account" --env PASSWORD \
		--publish "127.0.0.1:${port}:3389/tcp" --publish "127.0.0.1:${console_port}:8006/tcp" \
		--volume "$dir/storage:/storage:Z" --volume "$dir/shared:/shared:Z" --volume "$dir/oem:/oem:Z" \
		--stop-timeout 120 "$image" >/dev/null
}

# wait_ready LIMIT: wait up to LIMIT seconds until the setup script has left its marker
# and Windows answers on the RDP port, printing the container's newest log line while
# Windows installs.
wait_ready() {
	local limit=$1 port start=$SECONDS installing=0 line last=''
	port=$(profile_value port) || die "$profile has no port line"
	[[ -e $dir/shared/$marker ]] || installing=1
	while :; do
		if [[ $(container_state) != running ]]; then
			docker logs --tail 20 "$name" >&2 || true
			die "the container stopped; its last lines are above"
		fi
		if [[ -e $dir/shared/$marker ]] && rdp_answers "$port"; then
			break
		fi
		if ((SECONDS - start >= limit)); then
			die "Windows did not answer on 127.0.0.1:$port within $limit seconds; watch it at http://127.0.0.1:$console_port/ and run this command again"
		fi
		if ((installing)); then
			line=$(docker logs --tail 1 "$name" 2>&1 || true)
			if [[ -n $line && $line != "$last" ]]; then
				say "$line"
				last=$line
			fi
		fi
		sleep 5
	done
	say "Windows answers on 127.0.0.1:$port as $account; the profile is $profile"
}

cmd_up() {
	local limit='' state
	while (($# > 0)); do
		case $1 in
		--wait)
			(($# >= 2)) || usage_error "--wait needs a number of seconds"
			whole_number --wait "$2"
			limit=$2
			shift 2
			;;
		--no-wait)
			limit=0
			shift
			;;
		*) usage_error "unknown argument for up: $1" ;;
		esac
	done
	[[ -c /dev/kvm ]] || die "/dev/kvm is missing: enable virtualization (VT-x or SVM) and load the kvm module"
	[[ -c /dev/net/tun ]] || die "/dev/net/tun is missing: load the tun module"
	prepare
	state=$(container_state)
	if [[ $state != running ]]; then
		if [[ -n $state ]]; then
			docker rm "$name" >/dev/null
		fi
		start_container
		say "started the container; the web console is http://127.0.0.1:$console_port/"
	fi
	if [[ -z $limit ]]; then
		limit=600
		if [[ ! -e $dir/shared/$marker ]]; then
			limit=7200
			say "installing Windows; this downloads about 8 GB first"
		fi
	fi
	if ((limit > 0)); then
		wait_ready "$limit"
	fi
}

cmd_status() {
	local state port installed=no answers=no
	(($# == 0)) || usage_error "status takes no arguments"
	if [[ ! -e $profile ]]; then
		printf 'folder: %s\nprofile: missing; run scripts/windows-vm.sh up\n' "$dir"
		return 1
	fi
	port=$(profile_value port) || die "$profile has no port line"
	state=$(container_state)
	if [[ -e $dir/shared/$marker ]]; then
		installed=yes
	fi
	if [[ $state == running ]] && rdp_answers "$port"; then
		answers=yes
	fi
	printf 'folder: %s\nprofile: %s\ncontainer: %s\ninstalled: %s\nrdp on 127.0.0.1:%s: %s\n' \
		"$dir" "$profile" "${state:-none}" "$installed" "$port" "$answers"
	[[ $answers == yes ]]
}

cmd_stop() {
	(($# == 0)) || usage_error "stop takes no arguments"
	if [[ $(container_state) == running ]]; then
		say "shutting Windows down"
		docker stop "$name" >/dev/null
	fi
	say "the container is stopped"
}

# require_stopped_vm: fail unless the folder holds an installed VM that is not running and
# no save or restore was interrupted in it.
require_stopped_vm() {
	local leftover
	[[ -e $profile && -d $dir/storage ]] || die "$dir holds no VM"
	[[ -e $dir/shared/$marker ]] || die "Windows is not installed in $dir yet"
	[[ $(container_state) != running ]] || die "the VM is running; stop it first with: scripts/windows-vm.sh stop"
	for leftover in storage.saving storage.saved.old storage.restoring storage.old; do
		[[ ! -e $dir/$leftover ]] || die "$dir/$leftover is left from an interrupted save or restore; look at it, remove it and try again"
	done
}

# copy_disk FROM TO: copy a disk folder to a new folder, sharing blocks where the file
# system can and keeping holes. A failed copy is removed. The image marks its disk files
# no-copy-on-write on btrfs, which shares blocks only between such files, so the new
# folder gets the mark too, where the file system has it.
copy_disk() {
	mkdir -- "$2"
	chattr +C -- "$2" 2>/dev/null || true
	if ! cp -a --reflink=auto --sparse=always -- "$1/." "$2/"; then
		rm -rf -- "${2:?}"
		die "could not copy $1"
	fi
}

cmd_save() {
	(($# == 0)) || usage_error "save takes no arguments"
	require_stopped_vm
	say "copying the disk; this can take a few minutes"
	copy_disk "$dir/storage" "$dir/storage.saving"
	if [[ -d $dir/storage.saved ]]; then
		mv -- "$dir/storage.saved" "$dir/storage.saved.old"
	fi
	mv -- "$dir/storage.saving" "$dir/storage.saved"
	rm -rf -- "${dir:?}/storage.saved.old"
	say "saved the disk in $dir/storage.saved"
}

cmd_restore() {
	(($# == 0)) || usage_error "restore takes no arguments"
	require_stopped_vm
	[[ -d $dir/storage.saved ]] || die "$dir has no saved disk; make one with: scripts/windows-vm.sh save"
	say "copying the saved disk; this can take a few minutes"
	copy_disk "$dir/storage.saved" "$dir/storage.restoring"
	mv -- "$dir/storage" "$dir/storage.old"
	mv -- "$dir/storage.restoring" "$dir/storage"
	rm -rf -- "${dir:?}/storage.old"
	say "restored the disk from $dir/storage.saved"
}

dir=${GOPHER_RDP_WINDOWS_DIR:-$HOME/VMs/gopher-rdp-windows}
while (($# > 0)); do
	case $1 in
	-h | --help)
		usage
		exit 0
		;;
	--dir)
		(($# >= 2)) || usage_error "--dir needs a folder"
		dir=$2
		shift 2
		;;
	-*) usage_error "unknown option: $1" ;;
	*) break ;;
	esac
done
(($# > 0)) || usage_error "missing command"
command=$1
shift
case $command in
up | status | stop | save | restore) ;;
*) usage_error "unknown command: $command" ;;
esac
for arg in "$@"; do
	if [[ $arg == -h || $arg == --help ]]; then
		usage
		exit 0
	fi
done

[[ $dir == /* ]] || dir=$PWD/$dir
profile=$dir/windows.conf
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
rdp_port=${GOPHER_RDP_WINDOWS_PORT:-13389}
console_port=${GOPHER_RDP_WINDOWS_CONSOLE_PORT:-18006}
ram=${GOPHER_RDP_WINDOWS_RAM_GB:-6}
cpus=${GOPHER_RDP_WINDOWS_CPUS:-4}
whole_number GOPHER_RDP_WINDOWS_PORT "$rdp_port"
whole_number GOPHER_RDP_WINDOWS_CONSOLE_PORT "$console_port"
whole_number GOPHER_RDP_WINDOWS_RAM_GB "$ram"
whole_number GOPHER_RDP_WINDOWS_CPUS "$cpus"
command -v docker >/dev/null || die "docker is not installed"
docker version --format '{{.Server.Version}}' >/dev/null 2>&1 || die "docker does not answer for this account"

"cmd_$command" "$@"
