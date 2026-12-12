#!/bin/bash
# REMOTE-topology integration test against an HTCondor-CE.
#
#   test/offhost/ce/run.sh [condor|slurm]   set up, run, tear down (KEEP=1 keeps it up)
#   test/offhost/ce/run.sh ENV down         tear down
#
# ENV (default condor) is test/env/ce-condor or test/env/ce-slurm, run as
# compose project iri-offhost-ce-ENV with ce-remote added
# (compose.offhost.yaml). In ce-remote, with its own HTCondor configuration
# and signing key, `htcondor-iri serve` runs with IRI_BACKEND = CE and
# IRI_TOPOLOGY = REMOTE and serves the SciTokens issuer over HTTPS. The CE
# gets only what `htcondor-iri issuer schedd-config` prints (its config lines
# in config.d, its mapfile line in mapfiles.d), the installed binary, and the
# test CA in its trust store; the IDTOKENS drop-in is not applied. Then,
# through the API from ce-remote: status and account; a compute job that
# runs to completion on the CE's batch side; a job no route accepts (422,
# from a route-check job on the CE); filesystem tasks; and, through
# condor.Conn, the issuer's token accepted and another issuer's refused.
#
# Results, one JSON object per line: .cache/offhost/ce-ENV/results.jsonl.
# Exits non-zero unless every expected result is present and PASS.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
env=${1:-condor}
case $env in
condor | slurm) ;;
*) echo "usage: $0 [condor|slurm] [down]" >&2; exit 2 ;;
esac
envdir="$root/test/env/ce-$env"
out="$root/.cache/offhost/ce-$env"
export COMPOSE_PROJECT_NAME=iri-offhost-ce-$env
export OFFHOST_DIR="$out/build"
export CE_IMAGE=iri-ce-$env:${IRI_CE_TAG:-dev}
ISSUER=https://remote.iri.test:8443/issuer
API=https://remote.iri.test:8443/api/v2

compose() { docker compose -f "$envdir/compose.yaml" -f "$here/compose.offhost.yaml" "$@"; }

if [[ "${2:-}" == "down" ]]; then
    compose down -v --remove-orphans
    exit 0
fi

mkdir -p "$out" "$OFFHOST_DIR/certs"
: > "$out/results.jsonl"
record() { echo "$1" | tee -a "$out/results.jsonl"; }
result() { # test status summary
    record "$(jq -cn --arg t "$1" --arg s "$2" --arg m "$3" '{test:$t, status:$s, summary:$m}')"
}
# expect TEST WANT GOT SUMMARY
expect() {
    if [[ "$2" == "$3" ]]; then result "$1" PASS "$4 (got: $3)"; else result "$1" FAIL "$4: want $2, got $3"; fi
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

goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}  # the Docker host's, as GOARCH
echo "== building htcondor-iri, iri-test-issuer and iri-offhost-ce-client (linux/$goarch)"
export PATH="$HOME/sdk/go1.26.8/bin:$PATH"
(cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$OFFHOST_DIR/htcondor-iri" ./cmd/htcondor-iri &&
    GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$OFFHOST_DIR/iri-test-issuer" ./cmd/iri-test-issuer &&
    GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$OFFHOST_DIR/iri-offhost-ce-client" ./test/offhost/ce/client)
cp "$here/test.map" "$OFFHOST_DIR/test.map"
cp "$here/remote.conf" "$OFFHOST_DIR/remote.conf"
case $env in
condor) printf '%s\n' 'IRI_COMPUTE_RESOURCES = pool nosuch' 'IRI_COMPUTE_pool_QUEUE = default' 'IRI_COMPUTE_nosuch_QUEUE = nosuch' ;;
slurm) printf '%s\n' 'IRI_COMPUTE_RESOURCES = debug nosuch' 'IRI_COMPUTE_debug_QUEUE = debug' 'IRI_COMPUTE_nosuch_QUEUE = nosuch' ;;
esac >> "$OFFHOST_DIR/remote.conf"

if ! docker image inspect "$CE_IMAGE" >/dev/null 2>&1; then
    "$root/test/env/ce-common/prepare.sh"
    (cd "$envdir" && docker compose build)
fi

echo "== test CA and the IRI host's certificate"
docker run --rm -v "$OFFHOST_DIR/certs:/certs" --entrypoint bash "$CE_IMAGE" -ec '
cd /certs
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 \
    -subj "/CN=htcondor-iri offhost CE test CA" -keyout ca.key -out ca.crt 2>/dev/null
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj "/CN=remote.iri.test" \
    -keyout remote.key -out remote.csr 2>/dev/null
openssl x509 -req -in remote.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 \
    -extfile <(printf "subjectAltName=DNS:remote.iri.test\nextendedKeyUsage=serverAuth\n") \
    -out remote.crt 2>/dev/null
chmod 0644 ./*.key
rm -f ./*.csr ./*.srl ca.key'

echo "== starting $COMPOSE_PROJECT_NAME"
# Torn down on every exit, a failed setup step included, unless KEEP=1.
teardown() {
    if [[ "${KEEP:-0}" != 1 ]]; then
        compose down -v --remove-orphans >/dev/null 2>&1 || true
    fi
}
trap teardown EXIT
compose up -d --no-build --quiet-pull
CE=$(compose ps -q ce)
REMOTE=$(compose ps -q ce-remote)
# CE ready: its schedd advertised and htcondordb running.
poll 240 "CE ready" docker exec "$CE" sh -c \
    'condor_ce_status -schedd -af Name | grep -q . && test -s /var/log/condor-ce/.htcondordb_address'
if [[ $env == slurm ]]; then
    poll 240 "Slurm ready" docker exec "$CE" sh -c \
        '[ -e /run/iri-slurm-accounts.done ] && [ "$(sinfo -h -o %T 2>/dev/null | sort -u)" = idle ]'
fi
# The CE's CA, for the IRI host's SCITOKENS handshake.
docker exec "$CE" cat /etc/grid-security/certificates/ca.pem > "$OFFHOST_DIR/certs/ce-ca.pem"
# The CE: the test CA in its system trust store (the SciTokens library and
# htcondordb fetch the issuer's keys with it), and what the package puts
# there: the binary its task and route-check jobs run, and
# 60-htcondor-iri.conf (htcondordb's iri_* tables owned by htcondor-iri).
docker cp "$OFFHOST_DIR/htcondor-iri" "$CE:/usr/sbin/htcondor-iri"
docker exec -i "$CE" bash -c 'cat > /etc/condor-ce/config.d/60-htcondor-iri.conf' < "$root/packaging/condor-ce/60-htcondor-iri.conf"
docker exec "$CE" bash -ec '
chown root:root /usr/sbin/htcondor-iri; chmod 0755 /usr/sbin/htcondor-iri
cp /opt/offhost/certs/ca.crt /etc/pki/ca-trust/source/anchors/iri-offhost-test-ca.crt
update-ca-trust
for u in alice bob; do su $u -c "mkdir -p ~/iri-offhost"; done'

# The IRI host: its service account, the package's empty
# SEC_PASSWORD_DIRECTORY (issuer init creates the signing key in it), and
# the test issuer for API callers.
docker exec "$REMOTE" bash -ec '
getent passwd htcondor-iri >/dev/null || useradd -r -m -d /var/lib/htcondor-iri -s /sbin/nologin htcondor-iri
install -d -o htcondor-iri -g htcondor-iri -m 0700 /var/lib/condor-remote /var/lib/condor-remote/passwords.d /var/lib/htcondor-iri/state
install -m 0755 /opt/offhost/htcondor-iri /usr/sbin/htcondor-iri
install -d -m 0755 /etc/iri
setsid /opt/offhost/iri-test-issuer serve -listen 127.0.0.1:8900 -keys /etc/iri/issuer-keys.json >/var/log/iri-issuer.log 2>&1 </dev/null &'
poll 30 "test issuer" docker exec "$REMOTE" curl -sf http://127.0.0.1:8900/.well-known/openid-configuration

iri() { docker exec -u htcondor-iri "$REMOTE" /usr/sbin/htcondor-iri "$@"; }

echo "== htcondor-iri config check and issuer init (IRI host)"
if iri config check > "$out/config-check.txt" 2>&1; then
    result config-check PASS "config check accepts IRI_BACKEND = CE with IRI_TOPOLOGY = REMOTE"
else
    result config-check FAIL "config check: $(tail -5 "$out/config-check.txt" | tr '\n' ' ')"
fi
iri issuer init > "$out/schedd-config.txt"
line=$(iri issuer schedd-config -mapfile-line)
echo "mapfile line: $line"
grep -qxF -- "$line" "$out/schedd-config.txt"

echo "== the CE's administrator applies what schedd-config printed"
# Its configuration lines go last in config.d, after the environment's own
# START_LOCAL_UNIVERSE (fsop only); its mapfile line in mapfiles.d.
grep -v '^#' "$out/schedd-config.txt" | grep -v '^SCITOKENS ' | grep . > "$out/ce-offhost.conf"
docker exec -i "$CE" bash -c 'cat > /etc/condor-ce/config.d/99-htcondor-iri-offhost.conf' < "$out/ce-offhost.conf"
docker exec -i "$CE" bash -c 'cat > /etc/condor-ce/mapfiles.d/50-htcondor-iri.conf' <<<"$line"
if [[ $env == condor ]]; then
    # The test's own route policy: the pool takes the default queue only,
    # so a job for another queue matches no route.
    docker exec -i "$CE" bash -c 'cat > /etc/condor-ce/config.d/98-iri-offhost-routes.conf' <<'EOF'
JOB_ROUTER_ROUTE_Condor_Pool @=jrt
  TargetUniverse = 5
  REQUIREMENTS (queue ?: "default") == "default"
@jrt
JOB_ROUTER_ROUTE_NAMES = Condor_Pool
EOF
fi
before=$(docker exec "$CE" condor_ce_status -schedd -af DaemonLastReconfigTime)
docker exec "$CE" condor_ce_reconfig >/dev/null
poll 60 "CE schedd reconfig" docker exec "$CE" bash -c \
    "t=\$(condor_ce_status -schedd -af DaemonLastReconfigTime); [[ \$t != undefined && \$t -gt $before ]]"
# htcondordb reads its security settings at start only; the CE's master
# stops and starts it (it is not a DaemonCore daemon, so there is no
# condor_ce_restart for it).
docker exec "$CE" condor_ce_off -daemon HTCONDORDB >/dev/null
poll 60 "htcondordb stopped" docker exec "$CE" bash -c '! pgrep -x htcondordb'
docker exec "$CE" condor_ce_on -daemon HTCONDORDB >/dev/null
poll 60 "htcondordb started" docker exec "$CE" pgrep -x htcondordb

echo "== htcondor-iri serve (IRI host, CE backend, REMOTE topology)"
docker exec -d -u htcondor-iri "$REMOTE" bash -c 'exec /usr/sbin/htcondor-iri serve -debug > /tmp/iri-serve.log 2>&1'
poll 30 "issuer metadata reachable from the CE" docker exec "$CE" \
    curl -sf "$ISSUER/.well-known/openid-configuration"
meta=$(docker exec "$CE" curl -sf "$ISSUER/.well-known/openid-configuration")
if [[ $(jq -r .jwks_uri <<<"$meta") == "$ISSUER/jwks" ]] && docker exec "$CE" curl -sf "$ISSUER/jwks" | jq -e '.keys | length > 0' >/dev/null; then
    result issuer-https PASS "the CE fetches the issuer's metadata and JWKS over HTTPS with its system trust store"
else
    result issuer-https FAIL "issuer metadata: $meta"
fi

# api USER METHOD PATH [BODY]: the body, then a last line HTTP_STATUS=NNN.
api() {
    docker exec -i "$REMOTE" bash -s -- "$@" <<'EOF'
u=$1 m=$2 p=$3 b=${4:-}
t=$(/opt/offhost/iri-test-issuer mint -keys /etc/iri/issuer-keys.json -iss http://127.0.0.1:8900 -aud https://iri.test -sub "$u" -ttl 1h)
args=(-s -X "$m" -H "Authorization: Bearer $t" --cacert /opt/offhost/certs/ca.crt -w '\nHTTP_STATUS=%{http_code}')
[ -n "$b" ] && args+=(-H "Content-Type: application/json" --data "$b")
curl "${args[@]}" "https://remote.iri.test:8443/api/v2$p"
EOF
}
status_of() { sed -n 's/^HTTP_STATUS=//p' <<<"$1"; }
body_of() { sed '/^HTTP_STATUS=/d' <<<"$1"; }

echo "== status and account"
r=$(api alice GET /facility)
expect facility 200 "$(status_of "$r")" "GET /facility"
compute_status() { body_of "$(api alice GET /status/resources)" | jq -r '[.[] | select(.group == "compute") | .current_status] | join(" ")'; }
cs="" deadline=$((SECONDS + 90))
until [[ $cs =~ ^up( up)*$ ]] || (( SECONDS >= deadline )); do
    cs=$(compute_status)
    [[ $cs =~ ^up( up)*$ ]] || sleep 1 # poll interval
done
expect status-compute "up up" "$cs" "the compute resources' status from the CE's schedd, read with the service token"
r=$(api alice GET /account/projects)
expect account-projects "200 []" "$(status_of "$r") $(body_of "$r" | jq -c .)" "GET /account/projects (IRI_ACCOUNT_SOURCE = none)"
if docker exec "$REMOTE" grep -qE 'keeping (them|incidents) in memory' /tmp/iri-serve.log; then
    result status-store FAIL "the server keeps incidents in memory: htcondordb refused it ($(docker exec "$REMOTE" grep -m1 -E 'in memory' /tmp/iri-serve.log))"
else
    result status-store PASS "incidents and events are in the CE's htcondordb, reached with the issuer's service token"
fi

echo "== a compute job through the off-host server"
rname=pool
[[ $env == slurm ]] && rname=debug
rid=$(body_of "$(api alice GET /compute/resources)" | jq -r --arg n "$rname" '.[] | select(.name == $n) | .id')
nosuch=$(body_of "$(api alice GET /compute/resources)" | jq -r '.[] | select(.name == "nosuch") | .id')
marker="iri-offhost-ce-$RANDOM$RANDOM"
spec=$(jq -cn --arg m "$marker" '{executable:"/bin/sh", arguments:["-c","echo \($m); id -un; pwd"], directory:"/home/alice/iri-offhost",
    stdout_path:"out.txt", resources:{exclusive_node_use:false}}')
r=$(api alice POST "/compute/job/$rid" "$spec")
expect compute-submit 200 "$(status_of "$r")" "submit through the off-host server, route-checked by a route-check job on the CE"
job=$(body_of "$r" | jq -r '.id // empty')
states="" final=""
deadline=$((SECONDS + 420))
while [[ -n $job ]] && (( SECONDS < deadline )); do
    j=$(body_of "$(api alice GET "/compute/status/$rid/$job?historical=false")")
    s=$(jq -r '.status.state // empty' <<<"$j")
    [[ -n $s && $s != "${states##* }" ]] && states="${states:+$states }$s"
    case $s in completed | failed | canceled | held) final=$j; break ;; esac
    sleep 2 # poll interval
done
echo "$final" > "$out/compute-final.json"
expect compute-completed "completed 0" "$(jq -r '"\(.status.state) \(.status.exit_code)"' <<<"${final:-null}")" "the job ran on the CE's batch side and completed (states: $states)"
outf=$(docker exec "$CE" bash -c 'f=/home/alice/iri-offhost/out.txt; [ -f $f ] && echo "$(stat -c %U $f) $(tr "\n" " " < $f)"' || true)
expect compute-output "alice $marker alice /home/alice/iri-offhost " "$outf" "the job's output on the CE's filesystem is alice's"
if [[ $env == slurm ]]; then
    routed=$(docker exec "$CE" bash -c "(condor_ce_history -const 'RoutedFromJobId == \"$job\"' -limit 1 -af GridResource; condor_ce_q -const 'RoutedFromJobId == \"$job\"' -af GridResource) | head -1")
    expect compute-routed "batch slurm" "$routed" "the CE's JobRouter sent it to Slurm"
else
    # The routed job, in the pool's schedd, reaches its history a moment
    # after the source job completes.
    poll 60 "routed job in the pool's history" docker exec "$CE" bash -c \
        "condor_history -const 'RoutedFromJobId == \"$job\"' -limit 1 -af JobStatus | grep -q ." || true
    routed=$(docker exec "$CE" bash -c "condor_history -const 'RoutedFromJobId == \"$job\"' -limit 1 -af Owner JobStatus")
    expect compute-routed "alice 4" "$routed" "the CE's JobRouter sent it to the HTCondor pool, where it completed as alice"
fi
rc=$(docker exec "$CE" bash -c "(condor_ce_q alice -const 'IriRouteCheck =?= true' -af ExitCode; condor_ce_history alice -const 'IriRouteCheck =?= true' -af ExitCode) | sort | uniq -c | tr -s ' ' | sed 's/^ //'")
if [[ $rc =~ ^[1-9][0-9]*\ 0$ ]]; then
    result route-check-job PASS "route-check jobs ran on the CE as alice and exited 0: $rc"
else
    result route-check-job FAIL "route-check jobs (count exit_code): $rc"
fi

echo "== a job no route accepts"
# Every job the CE has had so far; afterwards, every job but route checks.
last=$(docker exec "$CE" bash -c "(condor_ce_q -allusers -af ClusterId; condor_ce_history -af ClusterId) | sort -n | tail -1")
r=$(api alice POST "/compute/job/$nosuch" '{"executable":"/bin/true","directory":"/home/alice/iri-offhost"}')
new=$(docker exec "$CE" bash -c "c='ClusterId > ${last:-0} && IriRouteCheck =!= true'; (condor_ce_q -allusers -const \"\$c\" -af ClusterId; condor_ce_history -const \"\$c\" -af ClusterId) | wc -l")
expect no-route "422 0" "$(status_of "$r") $new" "a job for a queue no route serves is refused by the off-host route check and nothing is queued"
echo "no-route detail: $(body_of "$r" | jq -r .detail)"
if [[ $env == slurm ]]; then
    # The packaged routes drop the node count: the routed form, from a
    # route-check job, says so.
    r=$(api alice POST "/compute/job/$rid" '{"executable":"/bin/true","directory":"/home/alice/iri-offhost","resources":{"node_count":2}}')
    expect multinode-route "501" "$(status_of "$r")" "a 2-node job whose route drops the node count (ce-route route) is refused"
fi

echo "== filesystem tasks (local-universe jobs on the CE)"
fsid=$(body_of "$(api alice POST /filesystem/resources)" | jq -r '.[] | select(.name == "home") | .id')
# task_wait USER ID: the final task JSON.
task_wait() {
    local u=$1 id=$2 t s deadline=$((SECONDS + 90))
    while [[ -n $id ]] && (( SECONDS < deadline )); do
        t=$(body_of "$(api "$u" GET "/task/$id")")
        s=$(jq -r '.status // empty' <<<"$t")
        case $s in completed | failed | canceled) echo "$t"; return ;; esac
        sleep 1 # poll interval
    done
    echo null
}
r=$(api alice POST "/filesystem/mkdir/$fsid" '{"path":"/home/alice/iri-offhost/made-by-task","parent":true}')
mk=$(task_wait alice "$(body_of "$r" | jq -r '.task_id // empty')")
expect task-mkdir completed "$(jq -r .status <<<"$mk")" "mkdir through a filesystem task"
owner=$(docker exec "$CE" stat -c %U /home/alice/iri-offhost/made-by-task 2>/dev/null || true)
expect task-mkdir-owner alice "$owner" "the directory the task made on the CE is alice's"
r=$(api alice POST "/filesystem/ls/$fsid" '{"path":"/home/alice/iri-offhost"}')
ls=$(task_wait alice "$(body_of "$r" | jq -r '.task_id // empty')")
expect task-ls "completed true" "$(jq -r '"\(.status) \([.result.output[]?.name] | index("out.txt") != null)"' <<<"$ls")" "ls sees the compute job's output"
r=$(api bob POST "/filesystem/ls/$fsid" '{"path":"/home/alice/iri-offhost"}')
bt=$(task_wait bob "$(body_of "$r" | jq -r '.task_id // empty')")
expect task-as-bob "failed" "$(jq -r .status <<<"$bt")" "bob's ls of alice's directory runs as bob on the CE and fails"

echo "== the CE's view of the server's identities"
docker exec "$CE" cat /var/log/condor-ce/SchedLog > "$out/SchedLog"
if grep -q 'QMGMT_WRITE_CMD) from alice@users.htcondor.org' "$out/SchedLog" &&
    grep -q 'AuthMethod=SCITOKENS, AuthId=https://remote.iri.test:8443/issuer,alice' "$out/SchedLog"; then
    result schedd-identity PASS "the CE schedd authenticated alice by SCITOKENS from the server's issuer and ran her submits as alice@users.htcondor.org"
else
    result schedd-identity FAIL "no SCITOKENS authentication of alice from the issuer, or no QMGMT_WRITE_CMD from her, in $out/SchedLog"
fi
if grep -qE 'QMGMT_WRITE_CMD\) from htcondor-iri@' "$out/SchedLog"; then
    result no-service-write FAIL "a QMGMT_WRITE_CMD ran as the service account"
else
    result no-service-write PASS "no write ran as the service account"
fi

echo "== tokens: the server's issuer accepted, another issuer refused"
docker exec -u htcondor-iri "$REMOTE" /opt/offhost/iri-offhost-ce-client issuers -marker "$marker-tok" \
    > "$out/issuers.out" 2> "$out/issuers.log" || true
grep '^RESULT ' "$out/issuers.out" | sed 's/^RESULT //' | tee -a "$out/results.jsonl" || true
n=$(docker exec "$CE" bash -c "condor_ce_q -allusers -const 'IriOffhostMarker == \"$marker-tok-rogue\"' -af ClusterId | wc -l")
expect wrong-issuer-nothing-queued 0 "$n" "nothing was queued with the other issuer's token"
if docker exec "$CE" grep -qF "Failed to map SCITOKENS authenticated identity 'https://remote.iri.test:8444/rogue,alice'" /var/log/condor-ce/SchedLog; then
    result wrong-issuer-unmapped PASS "the CE schedd verified the other issuer's token and found no mapping for it"
else
    result wrong-issuer-unmapped FAIL "the CE schedd's log has no failed mapping for the other issuer's token"
fi

docker exec "$REMOTE" cat /tmp/iri-serve.log > "$out/serve.log" || true
docker exec "$CE" tar -C /var/log/condor-ce -cf - . 2>/dev/null | (mkdir -p "$out/condor-ce-logs" && tar -xf - -C "$out/condor-ce-logs") || true

# Verdict: every expected result present and PASS.
expected=(config-check issuer-https facility status-compute account-projects status-store compute-submit compute-completed
    compute-output compute-routed route-check-job no-route task-mkdir task-mkdir-owner task-ls task-as-bob schedd-identity
    no-service-write issuer-accepted wrong-issuer-refused wrong-issuer-nothing-queued wrong-issuer-unmapped)
[[ $env == slurm ]] && expected+=(multinode-route)
rc=0
for t in "${expected[@]}"; do
    s=$(jq -r --arg t "$t" 'select(.test == $t) | .status' "$out/results.jsonl" | head -1)
    if [[ "$s" != PASS ]]; then
        echo "MISSING or FAILED: $t ($s)" >&2
        rc=1
    fi
done
echo "== ${#expected[@]} expected results; exit $rc; results in $out/results.jsonl"
exit $rc
