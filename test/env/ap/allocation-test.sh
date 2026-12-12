#!/bin/bash
# Allocations against the running `ap` environment with its real
# htcondordb, through the API and `htcondor-iri allocation`:
#
#   - The CLI (as root, so as condor@iri-ap.test) creates
#     allocations; as another identity it is refused and writes nothing.
#   - Jobs submitted with condor_submit reach the history; `allocation
#     reconcile-now` charges each once (a second pass charges none), and
#     counts a running job's time so far.
#   - GET /account shows the allocation, usage and job counts from the
#     tables.
#   - IRI_ALLOCATION_ENFORCEMENT = deny: an API submit to a project with
#     nothing left answers 403; after a credit, a job whose duration fits
#     is accepted and one whose duration does not is refused.
#   - IRI_ALLOCATION_HOLD_IDLE_JOBS: a pass holds an idle IRI-submitted job
#     of the exhausted project, and releases it after the credit; bob's idle
#     condor_submit jobs of the same project stay idle, never held.
#   - An idle IRI-submitted job declaring a duration reserves node-hours:
#     /account and `allocation usage` show it, and an API submit that would
#     fit without it is refused. A condor_submit job with a duration
#     reserves nothing.
#   - A project with no allocation in force is refused under deny.
#
# The server's own passes are an hour apart; every pass the checks depend
# on is driven with reconcile-now. Needs `env.sh up` first. Prints one
# PASS/FAIL line per check and the totals; exits 1 on any failure.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../../.." && pwd)
C=${IRI_AP_CONTAINER:-iri-ap-ap}
DIR=/tmp/iri-alloc-test
CONF=/etc/condor/config.d/73-iri-allocation-test.conf
PORT=18444
ISS=http://127.0.0.1:18901
AUD=https://iri.test
run=$(date +%s)
P=AllocP$run # alice and bob; 0.01 node-hours (36 s)
Q=AllocQ$run # bob; 100 node-hours, one long-running job
N=AllocN$run # alice; no allocation
pass=0
fail=0

ok() { pass=$((pass + 1)); echo "PASS $1"; }
bad() { fail=$((fail + 1)); echo "FAIL $1${2:+: $2}"; }
dx() { docker exec "$C" "$@"; }
dxi() { docker exec -i "$C" "$@"; }

cleanup() {
    for u in alice bob; do
        dx su $u -c "condor_rm -constraint 'ProjectName == \"$P\" || ProjectName == \"$Q\" || ProjectName == \"$N\"'" >/dev/null 2>&1 || true
    done
    dx bash -c "pkill -f '${DIR%?}[${DIR: -1}]/'; rm -rf $DIR $CONF" >/dev/null 2>&1 || true
}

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
* alice $P,$N
* bob $P,$Q
EOF
dxi bash -c "cat > $CONF" <<EOF
IRI_BACKEND = AP
IRI_TOPOLOGY = COLOCATED
IRI_LISTEN = 127.0.0.1:$PORT
# Plain HTTP: the test does not use the host's HTCondor certificate.
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
# The script sends standard error to serve.log itself.
IRI_LOG =
IRI_FACILITY_NAME = IRI AP test facility
IRI_FACILITY_SHORT_NAME = iriap
IRI_SITE_NAME = Test site
IRI_SITE_LOCATION = Madison, WI, United States
IRI_COMPUTE_RESOURCES = pool
IRI_FILESYSTEMS = home
IRI_FILESYSTEM_home_ROOT = /home
IRI_ACCOUNT_SOURCE = htcondor
IRI_ACCOUNT_PROJECT_MAP = $DIR/projects.map
IRI_ALLOCATION_ENFORCEMENT = deny
IRI_ALLOCATION_HOLD_IDLE_JOBS = true
IRI_ALLOCATION_RECONCILE_INTERVAL = 3600
IRI_STATUS_STORE = htcondordb
IRI_AUTH_PROVIDERS = amsc
IRI_AUTH_amsc_TYPE = amsc_keycard
IRI_AUTH_amsc_ISSUER = $ISS
IRI_AUTH_amsc_AUDIENCE = $AUD
IRI_AUTH_amsc_PROJECT_MAP = $DIR/projects.json
IRI_AUTH_amsc_REVOCATION_CHECK = false
EOF
dx chmod 755 $DIR

# poll CMD... : rerun CMD until it succeeds or the deadline passes.
poll() {
    local deadline=$((SECONDS + ${POLL_TIMEOUT:-60}))
    until "$@" >/dev/null 2>&1; do
        if ((SECONDS >= deadline)); then return 1; fi
        sleep 0.5
    done
}
cli() { dx env "$@"; }
alloc() { dx $DIR/htcondor-iri allocation "$@"; }
# sql QUERY: the number of rows htcondordb answers.
sql() { dx htcondordb-cli -format json -e "$1" | python3 -c "import json,sys; t=sys.stdin.read().strip(); print(len(json.loads(t)) if t.startswith('[') else sum(1 for l in t.splitlines() if l.strip().startswith('{')))"; }

# --- issuer and server (its first pass runs now, before any test job) ----
docker exec -d "$C" bash -c "$DIR/iri-test-issuer serve -listen ${ISS#http://} -keys $DIR/keys.json > $DIR/issuer.log 2>&1"
docker exec -d "$C" bash -c "$DIR/htcondor-iri serve > $DIR/serve.log 2>&1"
up() { dx curl -sf -o /dev/null http://127.0.0.1:$PORT/api/v2/facility && dx test -s $DIR/keys.json; }
firstpass() { dx grep -q "allocation reconciler pass" $DIR/serve.log; }
if poll up && poll firstpass; then ok "server, issuer and the server's first pass"; else
    bad "server, issuer and the server's first pass"
    dx tail -20 $DIR/serve.log $DIR/issuer.log || true
    exit 1
fi
mint() { dx $DIR/iri-test-issuer mint -keys $DIR/keys.json -iss $ISS -aud $AUD -sub "$1-sub" -project "amsc-$1" -ttl 1h; }
ALICE=$(mint alice)
BOB=$(mint bob)

# get|post TOKEN PATH [BODY]: CODE and BODY are set.
call() {
    local method=$1 tok=$2 path=$3 data=${4:-} out
    local args=(-s -w '\n%{http_code}' -X "$method" -H "Authorization: Bearer $tok")
    [[ -z $data ]] || args+=(-H 'Content-Type: application/json' -d "$data")
    out=$(dx curl "${args[@]}" "http://127.0.0.1:$PORT/api/v2$path")
    CODE=${out##*$'\n'}
    BODY=${out%$'\n'*}
}
py() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)" <<<"$BODY"; }

# --- allocations through the CLI -------------------------------------------
PA=$(alloc create -project "$P" -amount 0.01 -from -1h -reason "integration test" 2>&1) &&
    [[ $PA =~ ^[0-9a-f-]{36}$ ]] && ok "allocation create $P (as root)" || bad "allocation create $P" "$PA"
out=$(alloc create -project "$Q" -amount 100 -from -1h -reason "integration test" 2>&1) &&
    ok "allocation create $Q" || bad "allocation create $Q" "$out"
out=$(alloc create -project "$P" -amount 5 -reason overlap 2>&1) && rc=0 || rc=$?
if [[ $rc == 1 && $out == *"may not overlap"* ]]; then ok "overlapping allocation refused"; else bad "overlapping allocation refused" "rc=$rc $out"; fi
# Each identity gets a state directory of its own (the server's belongs to
# condor), so the command reaches htcondordb, whose owner check is tested.
for who in alice htcondor-iri; do
    out=$(cli _CONDOR_IRI_SERVICE_USER=$who _CONDOR_IRI_STATE_DIR=/tmp/iri-state-$who $DIR/htcondor-iri allocation create -project "Forged$run" -amount 1 -reason forged 2>&1) && rc=0 || rc=$?
    if [[ $rc == 1 && $out == *"read-only table"*"not permitted"* ]]; then ok "allocation create as $who refused"; else bad "allocation create as $who refused" "rc=$rc $out"; fi
done
n=$(sql "SELECT Id FROM iri_allocations WHERE Project == \"Forged$run\"")
if [[ $n == 0 ]]; then ok "no forged allocation stored"; else bad "no forged allocation stored" "$n"; fi

call GET "$ALICE" /compute/resources
RID=$(py "d[0]['id']")
spec() { echo "{\"executable\": \"/bin/true\", \"directory\": \"/home/alice\", \"attributes\": {\"account\": \"$P\"${1:+, \"duration\": $1}}}"; }
# stuck [DURATION]: an API job asking for 1 TiB of memory: it never matches.
stuck() { echo "{\"executable\": \"/bin/true\", \"directory\": \"/home/alice\", \"resources\": {\"memory\": 1099511627776}, \"attributes\": {\"account\": \"$P\"${1:+, \"duration\": $1}}}"; }
# While $P still has node-hours, alice queues an API job that stays idle.
call POST "$ALICE" "/compute/job/$RID" "$(stuck)"
IDLE=$(py "d.get('id', '')")
IDLEC=${IDLE%.*}
if [[ $CODE == 200 && -n $IDLE ]]; then ok "an API job of $P that stays idle: $IDLE"; else bad "an API job of $P that stays idle" "$CODE $BODY"; fi

# --- jobs ----------------------------------------------------------------------
dxi bash -c "cat > $DIR/p.sub; chmod 644 $DIR/p.sub" <<EOF
executable = /bin/sleep
arguments = 25
+ProjectName = "$P"
queue 2
EOF
# r.sub: a job declaring 30 min that cannot match, so it stays idle.
dxi bash -c "cat > $DIR/r.sub; chmod 644 $DIR/r.sub" <<EOF
executable = /bin/sleep
arguments = 1
requirements = false
allowed_execute_duration = 1800
+ProjectName = "$P"
queue
EOF
dxi bash -c "cat > $DIR/q.sub; chmod 644 $DIR/q.sub" <<EOF
executable = /bin/sleep
arguments = 600
+ProjectName = "$Q"
queue
EOF
dx su alice -c "cd /tmp && condor_submit -terse $DIR/p.sub" >/dev/null
dx su bob -c "cd /tmp && condor_submit -terse $DIR/q.sub" >/dev/null
dx condor_reschedule >/dev/null
inhist() { [[ $(sql "SELECT ClusterId FROM history WHERE ProjectName == \"$P\"") == 2 ]]; }
running() { [[ $(sql "SELECT ClusterId FROM jobs WHERE ProjectName == \"$Q\" && JobStatus == 2") == 1 ]]; }
if POLL_TIMEOUT=180 poll inhist; then ok "2 $P jobs in htcondordb history"; else bad "2 $P jobs in htcondordb history"; fi
if POLL_TIMEOUT=60 poll running; then ok "the $Q job running in the mirror"; else bad "the $Q job running in the mirror"; fi

# --- reconcile -------------------------------------------------------------------
out=$(alloc reconcile-now -json 2>&1)
if [[ $(python3 -c "import json,sys; d=json.loads(sys.argv[1]); print(d['charged'], d['queue'] >= 1)" "$out") == "2 True" ]]; then
    ok "reconcile-now: 2 jobs charged, the running job in the queue table"
else bad "reconcile-now" "$out"; fi
out=$(alloc reconcile-now -json 2>&1)
if [[ $(python3 -c "import json,sys; print(json.loads(sys.argv[1])['charged'])" "$out") == 0 ]]; then
    ok "second reconcile-now charges nothing"
else bad "second reconcile-now" "$out"; fi
n=$(sql "SELECT Id FROM iri_usage_ledger WHERE Kind == \"job\" && Project == \"$P\"")
if [[ $n == 2 ]]; then ok "ledger: 2 entries for $P"; else bad "ledger entries for $P" "$n"; fi
n=$(sql "SELECT Id FROM iri_usage_running WHERE Project == \"$Q\"")
if [[ $n == 1 ]]; then ok "running table: 1 job of $Q"; else bad "running table for $Q" "$n"; fi

# --- the API reads the tables ---------------------------------------------------
call GET "$ALICE" "/account/projects/$P/project_allocations"
read -r amount jobs usage remaining <<<"$(py "d[0]['entries'][0]['allocation'], d[0]['entries'][0]['attributes']['jobs'], d[0]['entries'][0]['usage'], d[0]['entries'][0]['attributes']['remaining']")"
if [[ $CODE == 200 && $amount == 0.01 && $jobs == 2 ]] && python3 -c "import sys; u,r=float(sys.argv[1]),float(sys.argv[2]); sys.exit(not (u > 0.01 and r < 0))" "$usage" "$remaining"; then
    ok "$P: allocation 0.01, 2 jobs, usage $usage, remaining $remaining"
else bad "$P project allocation" "$CODE $BODY"; fi
AID=$(py "d[0]['id']")
if [[ $AID == "$PA" ]]; then ok "API allocation id is the CLI's"; else bad "API allocation id" "$AID != $PA"; fi
call GET "$ALICE" "/account/projects/$P/project_allocations/$AID/user_allocations"
if [[ $CODE == 200 && $(py "d[0]['entries'][0]['attributes']['jobs']") == 2 ]]; then ok "alice's user allocation: 2 jobs"; else bad "alice's user allocation" "$CODE $BODY"; fi
call GET "$BOB" "/account/projects/$P/project_allocations/$AID/user_allocations"
if [[ $CODE == 200 && $(py "d[0]['entries'][0]['attributes']['jobs'], d[0]['entries'][0]['usage']") == "0 0" ]]; then ok "bob's user allocation in $P: none of alice's jobs"; else bad "bob's user allocation" "$CODE $BODY"; fi
call GET "$BOB" "/account/projects/$Q/project_allocations"
if [[ $CODE == 200 && $(py "d[0]['entries'][0]['attributes']['running_jobs'], d[0]['entries'][0]['attributes']['jobs'], d[0]['entries'][0]['usage'] > 0") == "1 0 True" ]]; then
    ok "$Q: 1 running job counted so far"
else bad "$Q running usage" "$CODE $BODY"; fi
call GET "$ALICE" "/account/projects/$Q/project_allocations"
if [[ $CODE == 404 ]]; then ok "alice cannot read $Q (404)"; else bad "alice reads $Q" "$CODE"; fi

# --- holding while nothing is left: API jobs only ---------------------------
dx su bob -c "cd /tmp && condor_submit -terse -a 'requirements = false' $DIR/p.sub" >/dev/null
# The first pass after $P ran out (above) may already have held alice's
# API job; bob's jobs are new.
idle() { [[ $(sql "SELECT ClusterId FROM jobs WHERE ProjectName == \"$P\" && Owner == \"bob\" && JobStatus == 1") == 2 ]]; }
if poll idle; then ok "bob's 2 idle condor_submit jobs of $P in the mirror"; else bad "idle $P jobs in the mirror" "$(dx htcondordb-cli -format json -e "SELECT ClusterId, ProcId, Owner, JobStatus FROM jobs WHERE ProjectName == \"$P\"")"; fi
alloc reconcile-now >/dev/null 2>&1
held() { [[ $(dx condor_q -allusers -const "ClusterId == $IDLEC && JobStatus == 5 && regexp(\"^htcondor-iri: project $P has not enough of its allocation left\", HoldReason)" -af ClusterId | wc -l) -eq 1 ]]; }
if poll held; then ok "a pass held alice's idle API job of $P"; else bad "a pass held alice's API job" "$(dx condor_q -allusers -const "ProjectName == \"$P\"" -af ClusterId JobStatus HoldReason)"; fi
# never [STATUS]: bob's 2 condor_submit jobs are idle and were never held.
never() { [[ $(dx condor_q -allusers -const "ProjectName == \"$P\" && Owner == \"bob\" && JobStatus == 1 && (NumHolds =?= undefined || NumHolds == 0)" -af ClusterId | wc -l) -eq 2 ]]; }
if never; then ok "bob's 2 condor_submit jobs of the exhausted $P left idle"; else bad "bob's condor_submit jobs left idle" "$(dx condor_q -allusers -const "ProjectName == \"$P\"" -af Owner JobStatus NumHolds HoldReason)"; fi

# --- the API under deny -----------------------------------------------------------
call POST "$ALICE" "/compute/job/$RID" "$(spec)"
if [[ $CODE == 403 && $BODY == *"$P"* ]]; then ok "submit with nothing left: 403"; else bad "submit with nothing left" "$CODE $BODY"; fi
call POST "$ALICE" "/compute/job/$RID" "$(spec 600)"
if [[ $CODE == 403 ]]; then ok "submit of 600 s with nothing left: 403"; else bad "submit of 600 s with nothing left" "$CODE $BODY"; fi

out=$(alloc adjust -project "$P" -credit 1 -reason "integration test credit" 2>&1) && ok "allocation adjust -credit 1" || bad "allocation adjust" "$out"
# cancel ID: remove an accepted API job, and wait until the mirror no
# longer has it idle, so that it reserves nothing.
cancel() {
    CANCELLED=${1%.*}
    call DELETE "$ALICE" "/compute/cancel/$RID/$1"
    poll gone
}
gone() { [[ $(sql "SELECT ClusterId FROM jobs WHERE ClusterId == $CANCELLED && JobStatus == 1") == 0 ]]; }
call POST "$ALICE" "/compute/job/$RID" "$(spec 600)"
if [[ $CODE == 200 && $(py "'allocation_warning' in d['status']['meta_data']") == False ]]; then ok "submit of 600 s after the credit: 200"; else bad "submit of 600 s after the credit" "$CODE $BODY"; fi
cancel "$(py "d['id']")"
call POST "$ALICE" "/compute/job/$RID" "$(spec 36000)"
if [[ $CODE == 403 && $BODY == *"may use 10"* ]]; then ok "submit of 10 h after the credit: 403"; else bad "submit of 10 h after the credit" "$CODE $BODY"; fi

alloc reconcile-now >/dev/null 2>&1
released() { [[ $(dx condor_q -allusers -const "ClusterId == $IDLEC && JobStatus == 1" -af ClusterId | wc -l) -eq 1 ]]; }
if poll released; then ok "the next pass released alice's API job"; else bad "alice's API job released" "$(dx condor_q -allusers -const "ProjectName == \"$P\"" -af ClusterId JobStatus HoldReason)"; fi
if never; then ok "bob's 2 condor_submit jobs still idle, never held"; else bad "bob's condor_submit jobs never held" "$(dx condor_q -allusers -const "ProjectName == \"$P\"" -af Owner JobStatus NumHolds)"; fi

# --- reservations ----------------------------------------------------------------
# bob's condor_submit job declaring 30 min reserves nothing; alice's API
# job declaring 30 min that cannot match reserves 0.5 of the ~1 left.
dx su bob -c "cd /tmp && condor_submit -terse $DIR/r.sub" >/dev/null
call POST "$ALICE" "/compute/job/$RID" "$(stuck 1800)"
if [[ $CODE == 200 ]]; then ok "alice's API job declaring 30 min accepted"; else bad "alice's API job declaring 30 min" "$CODE $BODY"; fi
reserving() { [[ $(sql "SELECT ClusterId FROM jobs WHERE ProjectName == \"$P\" && AllowedExecuteDuration == 1800 && JobStatus == 1") == 2 ]]; }
if poll reserving; then ok "bob's and alice's 30 min jobs idle in the mirror"; else bad "the 30 min jobs idle in the mirror"; fi
alloc reconcile-now >/dev/null 2>&1
call GET "$BOB" "/account/projects/$P/project_allocations/$AID/user_allocations"
if [[ $CODE == 200 && $(py "d[0]['entries'][0]['attributes']['reserved'], d[0]['entries'][0]['attributes']['reserved_jobs']") == "0 0" ]]; then
    ok "bob's condor_submit job with a duration reserves nothing"
else bad "bob's condor_submit reservation" "$CODE $BODY"; fi
call GET "$ALICE" "/account/projects/$P/project_allocations/$AID/user_allocations"
if [[ $CODE == 200 && $(py "d[0]['entries'][0]['attributes']['reserved'], d[0]['entries'][0]['attributes']['reserved_jobs']") == "0.5 1" ]]; then
    ok "alice's user allocation: 0.5 reserved by her API job"
else bad "alice's reservation" "$CODE $BODY"; fi
call GET "$ALICE" "/account/projects/$P/project_allocations"
if [[ $CODE == 200 ]] && python3 -c "import sys; r=float(sys.argv[1]); sys.exit(not (0 < r < 0.5))" "$(py "d[0]['entries'][0]['attributes']['remaining']")"; then
    ok "$P: remaining under 0.5 after the reservation"
else bad "$P remaining after the reservation" "$CODE $BODY"; fi
out=$(alloc usage -project "$P" -user alice 2>&1)
if [[ $out == *"0.5 reserved by 1 queued jobs"* ]]; then ok "allocation usage shows alice's reservation"; else bad "allocation usage reservation" "$out"; fi
# 30 min would fit in the ~1 left without the reservation; with it, not.
call POST "$ALICE" "/compute/job/$RID" "$(spec 1800)"
if [[ $CODE == 403 && $BODY == *"reserved by its queued jobs"* ]]; then ok "submit of 30 min with 0.5 reserved: 403"; else bad "submit of 30 min with 0.5 reserved" "$CODE $BODY"; fi
call POST "$ALICE" "/compute/job/$RID" "$(spec 300)"
if [[ $CODE == 200 ]]; then ok "submit of 5 min with 0.5 reserved: 200"; cancel "$(py "d['id']")"; else bad "submit of 5 min with 0.5 reserved" "$CODE $BODY"; fi

# --- a project with no allocation, under deny -----------------------------------
nspec="{\"executable\": \"/bin/true\", \"directory\": \"/home/alice\", \"attributes\": {\"account\": \"$N\"}}"
call POST "$ALICE" "/compute/job/$RID" "$nspec"
if [[ $CODE == 403 && $(py "d.get('title'), 'has no allocation in force' in d.get('detail', '')") == "No allocation True" ]]; then
    ok "submit to $N (no allocation): 403 No allocation"
else bad "submit to $N (no allocation)" "$CODE $BODY"; fi
n=$(sql "SELECT ClusterId FROM jobs WHERE ProjectName == \"$N\"")
if [[ $n == 0 ]]; then ok "no $N job queued"; else bad "no $N job queued" "$n"; fi

# --- the record of changes ----------------------------------------------------------
n=$(sql "SELECT Id FROM iri_allocation_changes WHERE Project == \"$P\"")
out=$(alloc show "$P" 2>&1)
if [[ $n == 2 && $out == *"create"*"adjust"*"integration test credit"* ]]; then ok "2 change records for $P (create, adjust), with reasons"; else bad "change records" "$n $out"; fi
out=$(alloc list -project "$P" -json 2>&1)
# alice's accepted API jobs were canceled at once; one may have run first.
if [[ $(python3 -c "import json,sys; d=json.loads(sys.argv[1]); print(len(d), 2 <= d[0]['usage']['jobs'] <= 4, d[0]['usage']['adjustments'])" "$out") == "1 True -1" ]]; then
    ok "allocation list: 1 allocation, the 2 condor_submit jobs charged, -1 in adjustments"
else bad "allocation list" "$out"; fi

echo "allocation: $pass passed, $fail failed"
((fail == 0 && pass == 42))
