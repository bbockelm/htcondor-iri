#!/bin/bash
# REMOTE-topology integration test against the `ap` environment.
#
#   test/offhost/ap/run.sh        set up, run, tear down (KEEP=1 keeps it up)
#   test/offhost/ap/run.sh down   tear down
#
# Runs its own copy of test/env/ap (compose project iri-offhost, containers
# iri-offhost-ap and iri-offhost-remote, network iri-offhost;
# COMPOSE_PROJECT_NAME, IRI_OFFHOST_CONTAINER, IRI_OFFHOST_REMOTE_CONTAINER
# and IRI_OFFHOST_NETWORK name others), beside any other user of the shared
# environment. In iri-offhost-remote, with its own
# HTCondor configuration and signing key, `htcondor-iri serve` runs in the
# REMOTE topology and serves the SciTokens issuer over HTTPS. The AP gets
# only what `htcondor-iri issuer schedd-config` prints (plus a host
# certificate and the test CA in its trust store). Then, from the remote
# host, iri-offhost-client submits through condor.Conn.AsUser with the
# issuer's tokens and the AP's side is checked: Owner, output file, the
# schedd's log. Last, the mapfile line is removed and a submit must fail.
#
# The server listens on 443. It is started the way htcondor-iri.service
# starts it (as htcondor-iri, holding only CAP_NET_BIND_SERVICE, with
# no_new_privs), which binds 443 and then gives up the capability, and in
# the last step as root, which binds 443 and then runs as htcondor-iri with
# root saved, as HTCondor's daemons do.
#
# Results, one JSON object per line: .cache/offhost/ap/results.jsonl. Exits
# non-zero unless every expected result is present and PASS.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
envdir="$root/test/env/ap"
out="$root/.cache/offhost/ap"
export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-iri-offhost}
export OFFHOST_DIR="$out/build"
export IRI_SLOT_DIR="$out/slot"
export FIRSTTESTS_BIN_DIR="$out/firsttests"
export IRI_ENABLE=false
export IRI_OFFHOST_CONTAINER=${IRI_OFFHOST_CONTAINER:-iri-offhost-ap}
export IRI_OFFHOST_REMOTE_CONTAINER=${IRI_OFFHOST_REMOTE_CONTAINER:-iri-offhost-remote}
AP=$IRI_OFFHOST_CONTAINER
REMOTE=$IRI_OFFHOST_REMOTE_CONTAINER
ISSUER=https://remote.iri-ap.test/issuer

compose() { docker compose -f "$envdir/compose.yaml" -f "$here/compose.offhost.yaml" "$@"; }

if [[ "${1:-}" == "down" ]]; then
    compose down -v --remove-orphans
    exit 0
fi

mkdir -p "$out" "$OFFHOST_DIR/certs" "$IRI_SLOT_DIR/config.d" "$FIRSTTESTS_BIN_DIR"
: > "$out/results.jsonl"
record() { echo "$1" | tee -a "$out/results.jsonl"; }
result() { # test status summary
    record "{\"test\":\"$1\",\"status\":\"$2\",\"summary\":\"$3\"}"
}

# Poll a command until it succeeds or the deadline passes.
poll() { # seconds description command...
    local secs=$1 what=$2; shift 2
    local deadline=$((SECONDS + secs))
    until "$@" >/dev/null 2>&1; do
        if (( SECONDS >= deadline )); then
            echo "timed out after ${secs}s: $what" >&2
            return 1
        fi
        sleep 1
    done
}

# serve_as_service LOG: start the server in $REMOTE as htcondor-iri.service
# does: the service account, CAP_NET_BIND_SERVICE as its only (ambient)
# capability, no_new_privs.
serve_as_service() {
    docker exec -d -u 0 $REMOTE setpriv --reuid=htcondor-iri --regid=htcondor-iri --init-groups \
        --inh-caps=-all,+net_bind_service --ambient-caps=-all,+net_bind_service \
        --bounding-set=-all,+net_bind_service --no-new-privs \
        bash -c "exec /usr/sbin/htcondor-iri serve > $1 2>&1"
}
# ports PID: the TCP ports the process listens on, space-separated.
ports() { "$root/test/lib/listen_ports.sh" $REMOTE "$1" | tr '\n' ' '; }

goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}  # the Docker host's, as GOARCH
echo "== building htcondor-iri and iri-offhost-client (linux/$goarch)"
export PATH="$HOME/sdk/go1.26.8/bin:$PATH"
(cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$IRI_SLOT_DIR/htcondor-iri" ./cmd/htcondor-iri)
(cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$OFFHOST_DIR/iri-offhost-client" ./test/offhost/ap/client)
cp "$here/ap.conf" "$IRI_SLOT_DIR/config.d/offhost.conf"
cp "$here/remote.conf" "$OFFHOST_DIR/remote.conf"

if ! docker image inspect "${IRI_AP_IMAGE:-iri-ap:dev}" >/dev/null 2>&1; then
    "$envdir/env.sh" build
fi

echo "== test CA and host certificates"
# Throwaway test material, made with the image's OpenSSL 3.
docker run --rm -v "$OFFHOST_DIR/certs:/certs" --entrypoint bash "${IRI_AP_IMAGE:-iri-ap:dev}" -ec '
cd /certs
rm -f ./*.crt ./*.key ./*.csr ./*.srl
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 \
    -subj "/CN=htcondor-iri offhost test CA" -keyout ca.key -out ca.crt 2>/dev/null
for h in ap remote; do
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=$h.iri-ap.test" \
        -keyout $h.key -out $h.csr 2>/dev/null
    openssl x509 -req -in $h.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 \
        -extfile <(printf "subjectAltName=DNS:%s.iri-ap.test,DNS:%s\nextendedKeyUsage=serverAuth,clientAuth\n" $h $h) \
        -out $h.crt 2>/dev/null
done
chmod 0644 ./*.key
rm -f ./*.csr ./*.srl'

echo "== starting $AP and $REMOTE"
compose up -d --no-build
# The AP: host certificate (key 0600, root), the test CA in the system
# trust store (the SciTokens library fetches the issuer's keys with it),
# and an empty mapfile.
docker exec -u 0 $AP bash -ec '
install -d -m 0755 /etc/condor/offhost
install -m 0644 /opt/offhost/certs/ap.crt /etc/condor/offhost/ap.crt
install -m 0600 /opt/offhost/certs/ap.key /etc/condor/offhost/ap.key
: > /etc/condor/offhost/condor_mapfile
cp /opt/offhost/certs/ca.crt /etc/pki/ca-trust/source/anchors/iri-offhost-test-ca.crt
update-ca-trust
install -d -o alice -g alice -m 0755 /home/alice/iri-offhost'
poll 180 "AP ready" docker exec $AP bash -c \
    '[[ -n "$(condor_status -schedd -af Name)" && -n "$(condor_status -af Name)" ]]'

# The remote: the package's empty SEC_PASSWORD_DIRECTORY. issuer init
# creates the host's signing key (the keystore's key-encryption key) in it.
docker exec -u 0 $REMOTE bash -ec '
install -d -o htcondor-iri -g htcondor-iri -m 0700 /var/lib/condor-remote/passwords.d'
had_key=$(docker exec -u 0 $REMOTE bash -c 'test -e /var/lib/condor-remote/passwords.d/POOL && echo yes || echo no')

echo "== htcondor-iri issuer init (remote)"
docker exec -u htcondor-iri $REMOTE /usr/sbin/htcondor-iri issuer init | tee "$out/schedd-config.txt"
pool=$(docker exec -u 0 $REMOTE stat -c '%U:%a:%s' /var/lib/condor-remote/passwords.d/POOL 2>&1 || true)
if [[ "$pool" == "htcondor-iri:600:64" ]] &&
    { [[ $had_key == yes ]] || grep -q "generated this host's signing key /var/lib/condor-remote/passwords.d/POOL" "$out/schedd-config.txt"; }; then
    result signing-key PASS "issuer init created the host's signing key: POOL $pool (had one before: $had_key)"
else
    result signing-key FAIL "POOL after issuer init: $pool (had one before: $had_key)"
fi
line=$(docker exec -u htcondor-iri $REMOTE /usr/sbin/htcondor-iri issuer schedd-config -mapfile-line)
echo "mapfile line: $line"
grep -qF -- "$line" "$out/schedd-config.txt"

# reconfig_ap: condor_reconfig the AP and wait for the schedd to finish it.
reconfig_ap() {
    local before
    before=$(docker exec $AP condor_status -schedd -af DaemonLastReconfigTime)
    docker exec $AP condor_reconfig >/dev/null
    poll 60 "schedd reconfig" docker exec $AP bash -c \
        "t=\$(condor_status -schedd -af DaemonLastReconfigTime); [[ \$t != undefined && \$t -gt $before ]]"
}

echo "== the AP's administrator adds the mapfile line"
docker exec -u 0 -i $AP bash -c 'cat > /etc/condor/offhost/condor_mapfile' <<<"$line"
reconfig_ap

echo "== htcondor-iri serve without CAP_NET_BIND_SERVICE: port 443 is refused"
docker exec -u 0 $REMOTE pkill -x htcondor-iri || true
poll 30 "no server running" docker exec $REMOTE bash -c '! pgrep -x htcondor-iri'
nocap=$(docker exec -u htcondor-iri $REMOTE timeout 60 /usr/sbin/htcondor-iri serve 2>&1 || true)
echo "$nocap" > "$out/serve-nocap.log"
if grep -q 'cannot listen.*:443.*permission denied' <<<"$nocap"; then
    result no-capability PASS "as htcondor-iri without CAP_NET_BIND_SERVICE the server cannot bind 443"
else
    result no-capability FAIL "binding 443 without the capability did not fail as expected: $out/serve-nocap.log"
fi

echo "== htcondor-iri serve (remote, REMOTE topology, as htcondor-iri.service runs it)"
serve_as_service /tmp/iri-serve.log
# The AP fetches the issuer metadata and JWKS over HTTPS with its own
# trust store: the same path its SciTokens library takes.
poll 30 "issuer metadata reachable from the AP" docker exec $AP \
    curl -sf "$ISSUER/.well-known/openid-configuration"
meta=$(docker exec $AP curl -sf "$ISSUER/.well-known/openid-configuration")
jwks=$(docker exec $AP curl -sf "$ISSUER/jwks")
echo "$meta" > "$out/metadata.json"
echo "$jwks" > "$out/jwks.json"
if python3 -c 'import json,sys; m=json.loads(sys.argv[1]); k=json.loads(sys.argv[2])
assert m["issuer"]==sys.argv[3] and m["jwks_uri"]==sys.argv[3]+"/jwks"
assert [x["alg"] for x in k["keys"]]==["ES256","RS256","ML-DSA-44"], k
assert k["keys"][2]["kty"]=="AKP" and all("d" not in x and "priv" not in x for x in k["keys"])
assert m["id_token_signing_alg_values_supported"]==["ES256","RS256","ML-DSA-44"]' "$meta" "$jwks" "$ISSUER"; then
    result issuer-https PASS "the AP fetches the issuer metadata and JWKS (ES256 signing; RS256 and ML-DSA-44 standby) over HTTPS"
else
    result issuer-https FAIL "issuer metadata or JWKS wrong: $out/metadata.json $out/jwks.json"
fi

pid=$(docker exec $REMOTE pgrep -x htcondor-iri || true)
svc=$(docker exec $REMOTE id -u htcondor-iri)
status=$([[ -n "$pid" ]] && docker exec $REMOTE grep -E '^(Uid|CapPrm|CapEff|CapAmb):' /proc/$pid/status | tr '\t\n' '  ')
listening=$([[ -n "$pid" ]] && ports "$pid")
# The server binds 443 with the unit's CAP_NET_BIND_SERVICE, then gives it
# up, so the commands it runs do not inherit it.
if [[ "$status" == *"Uid: $svc $svc $svc $svc "* && "$status" == *"CapPrm: 0000000000000000 "* &&
    "$status" == *"CapEff: 0000000000000000 "* && "$status" == *"CapAmb: 0000000000000000 "* &&
    " $listening" == *" 443 "* ]] && docker exec $REMOTE grep -q 'gave up CAP_NET_BIND_SERVICE' /tmp/iri-serve.log; then
    result service-start PASS "started as the unit starts it: uid $svc, listening on $listening, CAP_NET_BIND_SERVICE given up after binding (CapPrm/CapEff/CapAmb 0)"
else
    result service-start FAIL "pid ${pid:-none}: $status; listening on: $listening"
fi

echo "== submit through condor.Conn.AsUser from the remote host"
mark=$(docker exec $AP bash -c 'wc -l < /var/log/condor/SchedLog')
marker="iri-offhost-$(date +%s)-$RANDOM"
docker exec -u htcondor-iri $REMOTE /opt/offhost/iri-offhost-client submit -marker "$marker" \
    >"$out/submit.out" 2>"$out/submit.log" || true
grep '^RESULT ' "$out/submit.out" | sed 's/^RESULT //' | tee -a "$out/results.jsonl" || true
cluster=$(python3 -c 'import json,sys
for l in open(sys.argv[1]):
    d=json.loads(l)
    if d["test"]=="submit": print(d.get("details",{}).get("cluster","")); break' "$out/results.jsonl")

echo "== the AP's side"
if [[ -n "$cluster" ]] && docker exec $AP bash -c "
    f=/home/alice/iri-offhost/out.txt
    [[ \$(stat -c %U \$f) == alice ]] && grep -qx 2001 \$f && grep -qx alice \$f && grep -qx '$marker' \$f"; then
    result output-file PASS "the job's output on the AP is owned by and was written as alice"
else
    result output-file FAIL "out.txt missing, not alice's, or lacks the marker"
fi
docker exec $AP bash -c "tail -n +$((mark + 1)) /var/log/condor/SchedLog" > "$out/SchedLog.part"
# Every command from the remote host's connections names alice, bob or the
# service account, and the submit's QMGMT commands name alice.
if grep -E 'Calling HandleReq .* from alice@iri-ap\.test ' "$out/SchedLog.part" | grep -q 'QMGMT_WRITE_CMD'; then
    result schedd-log PASS "the schedd's D_COMMAND log names alice@iri-ap.test for the submit"
else
    result schedd-log FAIL "no QMGMT_WRITE_CMD from alice@iri-ap.test in $out/SchedLog.part"
fi
# Every command the schedd ran for the remote host's connections names
# alice, bob or the service account, and no write ran as the service
# account (its token carries condor:/READ only).
rip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' $REMOTE)
ids=$(grep -E "Calling HandleReq .* from [^ ]+ <$rip:" "$out/SchedLog.part" | sed -E 's/.* from ([^ ]+) <.*/\1/' | sort -u | tr '\n' ' ')
if [[ -n "$ids" ]] && ! grep -qE "QMGMT_WRITE_CMD\) from htcondor-iri@" "$out/SchedLog.part" &&
    [[ -z "$(tr ' ' '\n' <<<"$ids" | grep -vE '^((alice|bob|htcondor-iri)@iri-ap\.test)?$')" ]]; then
    result no-fallback PASS "commands from the remote host ran as: $ids; none as the service account wrote"
else
    result no-fallback FAIL "unexpected identities from the remote host: $ids"
fi

echo "== drop P-256: the server signs with the standby RS256 key at once"
docker exec -u htcondor-iri $REMOTE /opt/offhost/iri-offhost-client token -test sign-es256 -alg ES256 -marker "$marker-es256" \
    >"$out/token-es256.out" 2>"$out/token-es256.log" || true
grep '^RESULT ' "$out/token-es256.out" | sed 's/^RESULT //' | tee -a "$out/results.jsonl" || true
sed -i.bak '/^IRI_ISSUER_ALGORITHM/d' "$OFFHOST_DIR/remote.conf"
docker exec -u 0 $REMOTE pkill -x htcondor-iri || true
poll 30 "server stopped" docker exec $REMOTE bash -c '! pgrep -x htcondor-iri'
serve_as_service /tmp/iri-serve-rs256.log
poll 30 "server answering after the switch" docker exec $AP curl -sf "$ISSUER/jwks"
docker exec -u htcondor-iri $REMOTE /opt/offhost/iri-offhost-client token -test drop-p256 -alg RS256 -marker "$marker-rs256" \
    >"$out/token-rs256.out" 2>"$out/token-rs256.log" || true
grep '^RESULT ' "$out/token-rs256.out" | sed 's/^RESULT //' | tee -a "$out/results.jsonl" || true
jwks=$(docker exec $AP curl -sf "$ISSUER/jwks")
echo "$jwks" > "$out/jwks-after-drop.json"
if python3 -c 'import json,sys; k=json.loads(sys.argv[1])
assert [x["alg"] for x in k["keys"]]==["RS256","ML-DSA-44"], k' "$jwks"; then
    result p256-unpublished PASS "after the switch the JWKS holds only the RS256 and ML-DSA-44 keys"
else
    result p256-unpublished FAIL "JWKS after the switch: $out/jwks-after-drop.json"
fi
docker exec $REMOTE cat /tmp/iri-serve-rs256.log > "$out/serve-rs256.log" || true

echo "== the AP's administrator removes the mapfile line"
docker exec -u 0 $AP bash -c ': > /etc/condor/offhost/condor_mapfile'
reconfig_ap
addr=$(docker exec $AP condor_status -schedd -af MyAddress)
rmarker="$marker-refused"
docker exec -u htcondor-iri -e SCHEDD_ADDRESS="$addr" $REMOTE /opt/offhost/iri-offhost-client refused -marker "$rmarker" \
    >"$out/refused.out" 2>"$out/refused.log" || true
grep '^RESULT ' "$out/refused.out" | sed 's/^RESULT //' | tee -a "$out/results.jsonl" || true
n=$(docker exec $AP condor_q -allusers -const "IriOffhostMarker == \"$rmarker\"" -af ClusterId | wc -l)
if (( n == 0 )); then
    result refused-nothing-queued PASS "no job was queued without the mapfile line"
else
    result refused-nothing-queued FAIL "$n jobs queued without the mapfile line"
fi
docker exec $REMOTE cat /tmp/iri-serve.log > "$out/serve.log" || true

echo "== serve started as root runs as htcondor-iri with root saved and still sees a rotation"
jwks_count() { docker exec $AP curl -sf "$ISSUER/jwks" | python3 -c 'import json,sys; print(len(json.load(sys.stdin)["keys"]))'; }
docker exec -u 0 $REMOTE pkill -x htcondor-iri || true
poll 30 "server stopped" docker exec $REMOTE bash -c '! pgrep -x htcondor-iri'
# A rotation by root keeps the keystore the service account's.
docker exec -u 0 $REMOTE /usr/sbin/htcondor-iri issuer rotate > "$out/rotate-root-1.txt"
docker exec -d -u 0 $REMOTE bash -c 'exec /usr/sbin/htcondor-iri serve > /tmp/iri-serve-root.log 2>&1'
rootstart=PASS why=""
if ! poll 30 "root-started server answering" docker exec $AP curl -sf "$ISSUER/jwks"; then
    rootstart=FAIL why="the root-started server never answered"
else
    pid=$(docker exec $REMOTE pgrep -x htcondor-iri)
    uids=$(docker exec $REMOTE awk '/^Uid:/{print $2,$3,$4,$5}' /proc/$pid/status)
    svc=$(docker exec $REMOTE id -u htcondor-iri)
    before=$(jwks_count)
    docker exec -u 0 $REMOTE /usr/sbin/htcondor-iri issuer rotate > "$out/rotate-root-2.txt"
    owners=$(docker exec $REMOTE stat -c %U /var/lib/htcondor-iri/state /var/lib/htcondor-iri/state/issuer.json /var/lib/htcondor-iri/state/issuer.json.lock | sort -u | tr '\n' ' ')
    listening=$(ports "$pid")
    # As HTCondor's daemons run: effective (and filesystem) uid the
    # service account's, real and saved uid root.
    if [[ "$uids" != "0 $svc 0 $svc" ]]; then
        rootstart=FAIL why="server uids are $uids, not 0 $svc 0 $svc"
    elif [[ " $listening" != *" 443 "* ]]; then
        rootstart=FAIL why="the root-started server listens on '$listening', not 443"
    elif [[ "$owners" != "htcondor-iri " ]]; then
        rootstart=FAIL why="keystore owned by $owners"
    elif ! poll 150 "rotation visible in the JWKS" bash -c "[[ \$(docker exec $AP curl -sf '$ISSUER/jwks' | python3 -c 'import json,sys; print(len(json.load(sys.stdin)[\"keys\"]))') == $((before + 2)) ]]"; then
        rootstart=FAIL why="the JWKS kept $before keys after rotating both algorithms"
    else
        why="bound 443 as root, now uids (real effective saved fs) $uids; keystore owned by htcondor-iri after two root rotations; JWKS went from $before to $((before + 2)) keys (RS256 and ML-DSA-44 rotated)"
    fi
fi
result root-start $rootstart "$why"
docker exec $REMOTE cat /tmp/iri-serve-root.log > "$out/serve-root.log" || true

# Verdict: every expected result present and PASS.
expected=(signing-key no-capability service-start issuer-https locate submit cross-user service-scope complete output-file schedd-log no-fallback sign-es256 drop-p256 p256-unpublished refused refused-nothing-queued root-start)
rc=0
for t in "${expected[@]}"; do
    s=$(python3 -c 'import json,sys
for l in open(sys.argv[1]):
    d=json.loads(l)
    if d["test"]==sys.argv[2]: print(d["status"]); break' "$out/results.jsonl" "$t")
    if [[ "$s" != PASS ]]; then
        echo "MISSING or FAILED: $t ($s)" >&2
        rc=1
    fi
done
echo "== ${#expected[@]} expected results; exit $rc; results in $out/results.jsonl"
if [[ "${KEEP:-0}" != 1 ]]; then
    compose down -v --remove-orphans >/dev/null 2>&1 || true
fi
exit $rc
