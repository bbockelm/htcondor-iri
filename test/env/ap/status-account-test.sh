#!/bin/bash
# Status, account and storage against the running `ap` environment with its
# real htcondordb:
#
#   - `htcondor-iri incident` (as root, so as condor@iri-ap.test, the
#     tables' owner) writes an incident; GET /status/incidents and
#     /status/resources show it, and after `incident resolve` the resources
#     are up again.
#   - The same CLI run as another identity (IRI_SERVICE_USER=alice, htcondor-iri)
#     is refused by htcondordb and writes nothing.
#   - The project map (IRI_ACCOUNT_PROJECT_MAP) gives alice and bob their
#     projects; their jobs' ProjectName gives node-hour usage under
#     /account, once `htcondor-iri allocation reconcile-now` has charged
#     them. IRI_ACCOUNT_ALLOCATIONS is imported; IRI_ACCOUNT_DEFAULT_ALLOCATION
#     gives the other project its allocation. bob cannot see alice's project, even after labelling a job
#     of his own with it.
#   - /storage/locations gives alice her home directory.
#   - A compute job alice submits through the API runs as her OS account.
#
# Needs `env.sh up` first. Builds htcondor-iri and iri-test-issuer for the
# container, copies them and a test configuration in, starts both on ports of
# their own (18443, 18900), and removes all of it on exit. Prints one
# PASS/FAIL line per check and the totals; exits 1 on any failure.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../../.." && pwd)
C=${IRI_AP_CONTAINER:-iri-ap-ap}
DIR=/tmp/iri-sa-test
CONF=/etc/condor/config.d/72-iri-status-account-test.conf
PORT=18443
ISS=http://127.0.0.1:18900
AUD=https://iri.test
run=$(date +%s)
P1=SaProjA$run   # alice: two jobs (2 cpus and 1); bob: one job
P2=SaProjB$run   # alice only: one job
pass=0
fail=0

ok() { pass=$((pass + 1)); echo "PASS $1"; }
bad() { fail=$((fail + 1)); echo "FAIL $1${2:+: $2}"; }
dx() { docker exec "$C" "$@"; }
dxi() { docker exec -i "$C" "$@"; }

cleanup() {
    # [t]: the pattern must not match this bash -c's own command line.
    dx su bob -c "condor_rm -constraint 'ProjectName == \"$P2\"'" >/dev/null 2>&1 || true
    dx bash -c "pkill -f '${DIR%?}[${DIR: -1}]/'; rm -rf $DIR $CONF" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# --- build and install ---------------------------------------------------
arch=$(dx uname -m)
case "$arch" in
aarch64) goarch=arm64 ;;
x86_64) goarch=amd64 ;;
*) echo "unknown container arch $arch" >&2; exit 1 ;;
esac
bin=$(mktemp -d)
trap 'cleanup; rm -rf "$bin"' EXIT
(cd "$repo" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$bin/htcondor-iri" ./cmd/htcondor-iri &&
    GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$bin/iri-test-issuer" ./cmd/iri-test-issuer)
cleanup
dx mkdir -p $DIR
docker cp -q "$bin/htcondor-iri" "$C:$DIR/htcondor-iri"
docker cp -q "$bin/iri-test-issuer" "$C:$DIR/iri-test-issuer"
dxi bash -c "cat > $DIR/projects.json" <<'EOF'
{"project_mapping": {"amsc-alice": {"local_user": "alice"}, "amsc-bob": {"local_user": "bob"}}}
EOF
dxi bash -c "cat > $DIR/projects.map" <<EOF
* alice $P1,$P2
* bob $P1
EOF
dxi bash -c "cat > $CONF" <<EOF
IRI_BACKEND = AP
IRI_TOPOLOGY = COLOCATED
IRI_LISTEN = 127.0.0.1:$PORT
# Plain HTTP: the tests do not use the host's HTCondor host certificate.
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
# The script sends standard error to serve.log itself.
IRI_LOG =
IRI_FACILITY_NAME = IRI AP test facility
IRI_FACILITY_SHORT_NAME = iriap
IRI_SITE_NAME = Test site
IRI_SITE_LOCATION = Madison, WI, United States
IRI_COMPUTE_RESOURCES = pool
IRI_COMPUTE_pool_DESCRIPTION = the test pool
IRI_FILESYSTEMS = home tmp
IRI_FILESYSTEM_home_ROOT = /home
IRI_FILESYSTEM_tmp_ROOT = /tmp
IRI_FILESYSTEM_tmp_LOGICAL_NAME = scratch
IRI_FILESYSTEM_tmp_PURGE_DAYS = 30
IRI_PELICAN_FEDERATION_URL = pelican://osg-htc.org
IRI_ACCOUNT_SOURCE = htcondor
IRI_ACCOUNT_PROJECT_MAP = $DIR/projects.map
IRI_ACCOUNT_ALLOCATIONS = $P1:500
IRI_ACCOUNT_DEFAULT_ALLOCATION = 1000
IRI_STATUS_STORE = htcondordb
IRI_AUTH_PROVIDERS = amsc
IRI_AUTH_amsc_TYPE = amsc_keycard
IRI_AUTH_amsc_ISSUER = $ISS
IRI_AUTH_amsc_AUDIENCE = $AUD
IRI_AUTH_amsc_PROJECT_MAP = $DIR/projects.json
IRI_AUTH_amsc_REVOCATION_CHECK = false
EOF

# --- jobs for the account checks, submitted first so history fills -------
dxi bash -c "cat > $DIR/a.sub; chmod 644 $DIR/a.sub" <<EOF
executable = /bin/sleep
arguments = 3
request_cpus = \$(cpus)
+ProjectName = "\$(proj)"
queue proj, cpus from (
$P1, 2
$P2, 1
$P1, 1
)
EOF
dxi bash -c "cat > $DIR/b.sub; chmod 644 $DIR/b.sub" <<EOF
executable = /bin/sleep
arguments = 3
+ProjectName = "$P1"
queue
EOF
dx chmod 755 $DIR
dx su alice -c "cd /tmp && condor_submit -terse $DIR/a.sub" >/dev/null
dx su bob -c "cd /tmp && condor_submit -terse $DIR/b.sub" >/dev/null
# bob labels a job of his own with alice's project; it stays held, so it
# never reaches history or usage.
dx su bob -c "cd /tmp && condor_submit -terse -a hold=true -a 'MY.ProjectName = \"$P2\"' $DIR/b.sub" >/dev/null
dx condor_reschedule >/dev/null

# --- issuer and server ---------------------------------------------------
docker exec -d "$C" bash -c "$DIR/iri-test-issuer serve -listen ${ISS#http://} -keys $DIR/keys.json > $DIR/issuer.log 2>&1"
docker exec -d "$C" bash -c "$DIR/htcondor-iri serve > $DIR/serve.log 2>&1"

# poll CMD... : rerun CMD until it succeeds or the deadline passes.
poll() {
    local deadline=$((SECONDS + ${POLL_TIMEOUT:-60}))
    until "$@" >/dev/null 2>&1; do
        if ((SECONDS >= deadline)); then return 1; fi
        sleep 0.5
    done
}
up() { dx curl -sf -o /dev/null http://127.0.0.1:$PORT/api/v2/facility && dx test -s $DIR/keys.json; }
if poll up; then ok "server and issuer started"; else
    bad "server and issuer started"
    dx tail -20 $DIR/serve.log $DIR/issuer.log || true
    exit 1
fi
mint() { dx $DIR/iri-test-issuer mint -keys $DIR/keys.json -iss $ISS -aud $AUD -sub "$1-sub" -project "amsc-$1" -ttl 1h; }
ALICE=$(mint alice)
BOB=$(mint bob)

# get TOKEN PATH: the response body; CODE is set to the HTTP status.
get() {
    local path=$2 out auth=()
    [[ -z $1 ]] || auth=(-H "Authorization: Bearer $1")
    out=$(dx curl -s -w '\n%{http_code}' ${auth[@]+"${auth[@]}"} "http://127.0.0.1:$PORT/api/v2$path")
    CODE=${out##*$'\n'}
    BODY=${out%$'\n'*}
}
# jq-ish: py EXPR evaluates EXPR with d = BODY parsed.
py() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)" <<<"$BODY"; }

get "" /status/resources
rid() { python3 -c "import json,sys; print([r['id'] for r in json.load(sys.stdin) if r['name']==sys.argv[1]][0])" "$1" <<<"$BODY"; }
POOL=$(rid pool)
HOME_ID=$(rid home)
TMP=$(rid tmp)
if [[ $(py 'len(d)') == 4 ]]; then ok "4 resources (pool, home, tmp, pelican)"; else bad "resource count" "$(py 'len(d)')"; fi

status_of() { get "" "/status/resources/$1"; [[ $CODE == 200 && $(py 'd["current_status"]') == "$2" ]]; }

# --- incident through the CLI, visible through the API -------------------
cli() { dx env "$@"; }
name="Status-account test $run"
id=$(cli $DIR/htcondor-iri incident open -name "$name" -description "integration test" -resource pool -resource home 2>&1) &&
    [[ $id =~ ^[0-9a-f-]{36}$ ]] && ok "incident open (as root)" || bad "incident open" "$id"

seen() { get "" /status/incidents; [[ $CODE == 200 ]] && py "[i for i in d if i['id']=='$id']" | grep -q "$id"; }
if poll seen; then ok "incident visible via GET /status/incidents"; else bad "incident visible via GET /status/incidents" "$CODE"; fi
get "" "/status/incidents/$id"
if [[ $CODE == 200 && $(py 'd["status"], d["resolution"], len(d["resource_uris"]), len(d["event_uris"])') == "down unresolved 2 2" ]]; then
    ok "incident detail: down, unresolved, 2 resources, 2 events"
else bad "incident detail" "$CODE $(py 'd' 2>/dev/null)"; fi
if poll status_of "$POOL" down && poll status_of "$HOME_ID" down; then ok "pool and home down during the incident"; else bad "pool and home down during the incident" "$(py 'd' 2>/dev/null)"; fi
if poll status_of "$TMP" up; then ok "tmp unaffected (up)"; else bad "tmp unaffected" "$(py 'd' 2>/dev/null)"; fi

out=$(cli $DIR/htcondor-iri event add -incident "$id" -resource pool -status degraded -description "partly back" 2>&1) &&
    ok "event add (as root)" || bad "event add" "$out"
if poll status_of "$POOL" degraded; then ok "event moves pool to degraded"; else bad "event moves pool to degraded" "$(py 'd' 2>/dev/null)"; fi

out=$(cli $DIR/htcondor-iri incident resolve "$id" 2>&1) && ok "incident resolve" || bad "incident resolve" "$out"
if poll status_of "$POOL" up && poll status_of "$HOME_ID" up; then ok "pool and home up after resolve"; else bad "pool and home up after resolve" "$(py 'd' 2>/dev/null)"; fi
resolved() { get "" "/status/incidents/$id"; [[ $(py 'd["resolution"], len(d["event_uris"])') == "completed 5" ]]; }
if poll resolved; then ok "incident completed with 5 events"; else bad "incident completed with 5 events" "$(py 'd' 2>/dev/null)"; fi

# --- ownership: other identities cannot write the tables ------------------
forged="Forged $run"
# Each identity gets a state directory of its own (the server's belongs to
# condor), so the command reaches htcondordb, whose owner check is tested.
for who in alice htcondor-iri; do
    out=$(cli _CONDOR_IRI_SERVICE_USER=$who _CONDOR_IRI_STATE_DIR=/tmp/iri-state-$who $DIR/htcondor-iri incident open -name "$forged" -resource pool 2>&1) && rc=0 || rc=$?
    if [[ $rc == 1 && $out == *"read-only table"*"not permitted"* ]]; then ok "incident open as $who refused"; else bad "incident open as $who refused" "rc=$rc $out"; fi
    out=$(cli _CONDOR_IRI_SERVICE_USER=$who _CONDOR_IRI_STATE_DIR=/tmp/iri-state-$who $DIR/htcondor-iri event add -resource pool -status down -name "$forged" 2>&1) && rc=0 || rc=$?
    if [[ $rc == 1 && $out == *"read-only table"*"not permitted"* ]]; then ok "event add as $who refused"; else bad "event add as $who refused" "rc=$rc $out"; fi
done
n=$(cli $DIR/htcondor-iri incident list -all -json | python3 -c "import json,sys; print(sum(i['name']=='$forged' for i in json.load(sys.stdin)))")
m=$(cli $DIR/htcondor-iri event list -json | python3 -c "import json,sys; print(sum(e['name']=='$forged' for e in json.load(sys.stdin)))")
if [[ $n == 0 && $m == 0 ]]; then ok "no forged incident or event stored"; else bad "no forged rows" "incidents=$n events=$m"; fi

# --- account ---------------------------------------------------------------
# Wait for the four jobs to reach history in htcondordb.
inhist() {
    [[ $(dx htcondordb-cli -format json -e "SELECT ClusterId FROM history WHERE ProjectName == \"$P1\" || ProjectName == \"$P2\"" | grep -c ClusterId) == 4 ]]
}
if POLL_TIMEOUT=180 poll inhist; then ok "4 test jobs in htcondordb history"; else bad "4 test jobs in htcondordb history"; fi
# Usage comes from the allocation ledger: charge the jobs now rather than
# at the server's next pass.
out=$(cli $DIR/htcondor-iri allocation reconcile-now -json 2>&1)
if [[ $(python3 -c "import json,sys; print(json.loads(sys.argv[1])['checkpoint']['charged'] >= 4)" "$out") == True ]]; then
    ok "allocation reconcile-now: the 4 test jobs charged"
else bad "allocation reconcile-now" "$out"; fi

get "$ALICE" /account/projects
if [[ $(py "sorted(p['id'] for p in d if p['id'] in ('$P1','$P2','amsc-alice'))") == "['$P1', '$P2', 'amsc-alice']" ]]; then
    ok "alice's projects: $P1, $P2, amsc-alice"
else bad "alice's projects" "$CODE $BODY"; fi
get "$BOB" /account/projects
if [[ $(py "sorted(p['id'] for p in d if p['id'].startswith('SaProj') or p['id'].startswith('amsc'))" | grep -c "$P2") == 0 &&
    $(py "'$P1' in [p['id'] for p in d]") == True ]]; then ok "bob's projects: $P1, not $P2 (named on his own job)"; else bad "bob's projects" "$BODY"; fi
get "$BOB" "/account/projects/$P2/project_allocations"
if [[ $CODE == 404 ]]; then ok "bob: $P2 allocations 404"; else bad "bob: $P2 allocations 404" "$CODE"; fi

get "$ALICE" "/account/projects/$P1/project_allocations"
# Jobs ran ~3 s each: alice 2 cpus + 1 cpu, bob 1 cpu. One job = one node.
read -r alloc jobs nh ch <<<"$(py "d[0]['entries'][0]['allocation'], d[0]['entries'][0]['attributes']['jobs'], d[0]['entries'][0]['usage'], d[0]['entries'][0]['attributes']['core_hours']")"
if [[ $CODE == 200 && $alloc == 500 && $jobs == 3 ]] && python3 -c "import sys; nh,ch=float(sys.argv[1]),float(sys.argv[2]); sys.exit(not (0 < nh <= ch < 0.02))" "$nh" "$ch"; then
    ok "$P1: allocation 500, 3 jobs, usage $nh node-hours, $ch core-hours"
else bad "$P1 project allocation" "$CODE $BODY"; fi
PA=$(py "d[0]['id']")
get "$ALICE" "/account/projects/$P1/project_allocations/$PA/user_allocations"
if [[ $CODE == 200 && $(py "len(d), d[0]['entries'][0]['attributes']['jobs']") == "1 2" ]]; then
    ok "$P1 user allocation: alice's own 2 jobs only"
else bad "$P1 user allocation" "$CODE $BODY"; fi
get "$ALICE" "/account/projects/$P2/project_allocations"
if [[ $CODE == 200 && $(py "d[0]['entries'][0]['allocation'], d[0]['entries'][0]['attributes']['jobs']") == "1000 1" ]]; then
    ok "$P2: default allocation 1000, 1 job"
else bad "$P2 project allocation" "$CODE $BODY"; fi

# --- storage ---------------------------------------------------------------
# One storage resource per filesystem; each gives one location.
get "$ALICE" "/storage/locations/$HOME_ID"
if [[ $CODE == 200 && $(py "[(l['path'], l['shared']) for l in d]") == "[('/home/alice', False)]" ]]; then
    ok "home location: /home/alice, not shared"
else bad "home location" "$CODE $BODY"; fi
get "$ALICE" "/storage/locations/$TMP"
if [[ $CODE == 200 && $(py "[(l['path'], l['shared'], l.get('purge_policy_days')) for l in d]") == "[('/tmp', True, 30)]" ]]; then
    ok "tmp location: /tmp, shared, purged after 30 days"
else bad "tmp location" "$CODE $BODY"; fi
get "$ALICE" "/storage/access-endpoints/$HOME_ID"
if [[ $CODE == 200 && $(py 'len(d)') == 0 ]]; then ok "storage access endpoints: none"; else bad "storage access endpoints" "$CODE $BODY"; fi
get "$ALICE" "/storage/locations/$POOL"
if [[ $CODE == 404 ]]; then ok "compute resource has no storage locations (404)"; else bad "compute storage locations" "$CODE"; fi

# --- a compute job runs as the user's OS account -------------------------
# The Go compute tests (test/integration/compute) run every job as the one
# account running them; this checks the mapping to alice's uid.
post() { # TOKEN PATH JSON: as get, with JSON posted
    local out
    out=$(dx curl -s -w '\n%{http_code}' -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
        -d "$3" "http://127.0.0.1:$PORT/api/v2$2")
    CODE=${out##*$'\n'}
    BODY=${out%$'\n'*}
}
uidout=iri-sa-uid-$run.out
post "$ALICE" "/compute/job/$POOL" "{\"name\": \"uid\", \"executable\": \"/bin/sh\", \"arguments\": [\"-c\", \"id -un; id -u\"],
    \"directory\": \"/home/alice\", \"stdout_path\": \"$uidout\", \"resources\": {\"exclusive_node_use\": false}}"
JOB=$(py 'd["id"]' 2>/dev/null || true)
finished() { get "$ALICE" "/compute/status/$POOL/$JOB"; [[ $CODE == 200 && $(py 'd["status"]["state"]') == completed ]]; }
if [[ -n $JOB ]] && POLL_TIMEOUT=180 poll finished &&
    [[ $(dx cat "/home/alice/$uidout" | tr '\n' ' ') == "alice 2001 " && $(dx stat -c %U "/home/alice/$uidout") == alice ]]; then
    ok "API job $JOB ran as alice (id -un, id -u 2001; its output owned by alice)"
else bad "API job as alice's OS account" "$CODE $JOB $(dx cat "/home/alice/$uidout" 2>&1)"; fi
dx rm -f "/home/alice/$uidout"

echo "status-account: $pass passed, $fail failed"
((fail == 0))
