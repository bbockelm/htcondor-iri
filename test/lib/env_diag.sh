#!/bin/bash
# env_diag.sh PROJECT: print a compose project's container states, its
# containers' recent output and the Slurm daemons' logs to standard error,
# for a test environment that did not come up.
p=${1:?usage: env_diag.sh PROJECT}
{
	echo "=== $p: containers"
	docker ps -a --filter "label=com.docker.compose.project=$p" --format '{{.Names}} {{.Status}}'
	for c in $(docker ps -a --filter "label=com.docker.compose.project=$p" --format '{{.Names}}'); do
		echo "=== $c: output"
		docker logs --tail 60 "$c" 2>&1
		echo "=== $c: Slurm"
		docker exec "$c" sh -c 'sinfo -N -l 2>&1; scontrol show node 2>&1 | grep -E "NodeName|State|Reason"; for f in /var/log/slurm/*.log; do [ -f "$f" ] && { echo "--- $f"; tail -n 40 "$f"; }; done; ls -la /sys/fs/cgroup 2>&1 | head -5' 2>&1
	done
} >&2
