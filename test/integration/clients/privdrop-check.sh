#!/bin/bash
# The co-located server runs as HTCondor's daemons do (IRI_DROP_PRIVILEGES,
# default true): started by condor_master as root, it listens on a port
# below 1024 (IRI_LISTEN = :443), runs with effective ids condor and root
# saved, still submits a job owned by alice, and survives condor_master's
# SIGHUP.
#
#   privdrop-check.sh AP-CONTAINER BASE-URL ALICE-TOKEN-FILE
set -euo pipefail
AP=$1 BASE_URL=$2 TOK=$(cat "$3")
fail() { echo "privdrop: FAIL: $*" >&2; exit 1; }
api() { curl -sf -H "Authorization: Bearer $TOK" -H 'Content-Type: application/json' "$@"; }
want=$(docker exec "$AP" id -u condor)
wantg=$(docker exec "$AP" id -g condor)

ids() { # pid -> "Uid: r e s fs" and "Gid: ..." lines
	docker exec "$AP" grep -E '^(Uid|Gid|Groups):' "/proc/$1/status"
}
pid=$(docker exec "$AP" pgrep -x htcondor-iri) || fail "htcondor-iri is not running"
lines=$(ids "$pid")
echo "$lines" | sed 's/^/privdrop: pid '"$pid"' /'
[[ $(awk '/^Uid:/{print $2,$3,$4,$5}' <<<"$lines") == "0 $want 0 $want" ]] || fail "uids (real effective saved fs) are not 0 $want 0 $want (condor, root saved)"
[[ $(awk '/^Gid:/{print $2,$3,$4,$5}' <<<"$lines") == "0 $wantg 0 $wantg" ]] || fail "gids are not 0 $wantg 0 $wantg"
[[ $(awk '/^Groups:/{print $2}' <<<"$lines") == "$wantg" ]] || fail "supplementary groups are not just $wantg"
docker exec "$AP" grep -q 'running as the service account, with root saved' /var/log/condor/IriLog || fail "IriLog does not record the switch"
ports=$("$(dirname "$0")/../../lib/listen_ports.sh" "$AP" "$pid" | tr '\n' ' ')
echo "privdrop: pid $pid listens on: $ports"
[[ " $ports" == *" 443 "* ]] || fail "the server does not listen on 443 (IRI_LISTEN)"
[[ $(docker exec "$AP" cat /proc/sys/net/ipv4/ip_unprivileged_port_start) == 1024 ]] ||
	fail "ports below 1024 are not privileged in $AP"

# A job submitted as alice is still owned by alice: the IDTOKEN is minted
# from the key read before the drop.
rid=$(api "$BASE_URL/api/v2/compute/resources" | jq -r '.[0].id')
spec='{"name":"privdrop","executable":"/bin/true","directory":"/tmp","resources":{"node_count":1,"process_count":1},"attributes":{"duration":600}}'
job=$(api -X POST -d "$spec" "$BASE_URL/api/v2/compute/job/$rid" | jq -r '.id') || fail "submit refused"
[[ -n $job && $job != null ]] || fail "submit returned no job id"
owner=$(docker exec "$AP" bash -c "condor_q $job -af Owner; condor_history $job -limit 1 -af Owner" | head -1)
echo "privdrop: job $job owner $owner"
[[ $owner == alice ]] || fail "job $job is owned by '$owner', not alice"

# condor_reconfig sends SIGHUP; the server must survive it.
docker exec "$AP" condor_reconfig >/dev/null
deadline=$((SECONDS + 30))
until docker exec "$AP" grep -q 'received SIGHUP; reloading configuration' /var/log/condor/IriLog; do
	((SECONDS < deadline)) || fail "no SIGHUP reached the server"
	sleep 1
done
[[ $(docker exec "$AP" pgrep -x htcondor-iri) == "$pid" ]] || fail "the server did not survive SIGHUP (pid changed)"
api -o /dev/null "$BASE_URL/api/v2/compute/resources" || fail "the server stopped answering after SIGHUP"
echo "privdrop: PASS (port 443 bound as root, then euid $want with root saved; job $job owned by alice, survived SIGHUP)"
