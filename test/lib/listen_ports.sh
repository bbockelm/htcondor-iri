#!/bin/bash
# Print the TCP ports a process in a container listens on, one per line.
#
#   test/lib/listen_ports.sh CONTAINER PID
#
# Reads the process's own socket inodes and the kernel's TCP tables (state
# 0A is LISTEN), so a port held by another process is not reported. The
# exec is privileged: a process that changed its uids is not dumpable, and
# reading its descriptors then takes CAP_SYS_PTRACE.
set -euo pipefail
container=${1:?usage: $0 CONTAINER PID} pid=${2:?usage: $0 CONTAINER PID}
# shellcheck disable=SC2016 # expands in the container
docker exec --privileged -u 0 "$container" bash -c '
pid=$1
inodes=$(ls -l /proc/$pid/fd 2>/dev/null | sed -n "s/.*socket:\[\([0-9]*\)\]$/\1/p")
[[ -n $inodes ]] || exit 0
cat /proc/$pid/net/tcp /proc/$pid/net/tcp6 2>/dev/null |
	awk "\$4 == \"0A\" {split(\$2, a, \":\"); print a[length(a)], \$10}" |
	while read -r port inode; do
		grep -qxF "$inode" <<<"$inodes" && printf "%d\n" "0x$port"
	done | sort -un' _ "$pid"
