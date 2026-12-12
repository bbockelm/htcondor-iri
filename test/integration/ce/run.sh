#!/usr/bin/env bash
# CE-mode compute, end to end through the IRI API: htcondor-iri co-located on
# the CE (started by the CE's condor_master), jobs submitted as alice and bob
# with IDTOKENs, checked at the API, the CE schedd, the saved #SBATCH script
# and sacct.
#
#   run.sh [PHASE...]   PHASE: slurm | packaged | condor   (default: slurm condor)
#
#   slurm     ce-slurm with the htcondor-ce route change (CE_ROUTER_DEFAULTS):
#             1-node and 2-node jobs, field mapping, states, cancel, a job the
#             batch system refuses, route refusal, ownership, idempotency
#   packaged  ce-slurm with the packaged router defaults: a 2-node job is
#             refused (501) because the route drops the node count, 1-node
#             jobs still run
#   condor    ce-condor: one job end to end through the HTCondor route
#
# Output: one JSON object per check (test/firsttests/ce/lib.sh), then a
# summary. Exit status is non-zero if a check failed or the number of checks
# run differs from the number expected.
#
# Environment:
#   CE_ROUTER_DEFAULTS  the changed 01-ce-router-defaults.conf (slurm phase).
#                       Default: test/env/ce-slurm/config/router-defaults.route-attrs.
#   IRI_CE_PROJECT      compose project name prefix (default iri-compute-ce)
#   IRI_CE_TAG          tag of the iri-ce-condor and iri-ce-slurm images (default dev)
#   KEEP_ENVS=1         leave the environments running.

set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../../.." && pwd)
ENV_DIAG=$REPO/test/lib/env_diag.sh
# shellcheck source=../../firsttests/ce/lib.sh
. "$REPO/test/firsttests/ce/lib.sh"

PROJECT_PREFIX=${IRI_CE_PROJECT:-iri-compute-ce}
BUILD=$REPO/.cache/ce-it
: "${CE_ROUTER_DEFAULTS:=$ENV_DIR/ce-slurm/config/router-defaults.route-attrs}"

expected_checks() { case $1 in slurm) echo 54 ;; packaged) echo 8 ;; condor) echo 6 ;; esac; }

project() { echo "$PROJECT_PREFIX-$1"; }
dc() { local env=$1; shift; docker compose -p "$(project "$env")" -f "$ENV_DIR/$env/compose.yaml" "$@"; }

# The in-container prelude: wait_for, and api/api_raw (curl as a user with a
# freshly minted token).
PRELUDE='
set -uo pipefail
export PATH=/usr/local/bin:/usr/bin:/usr/sbin:/bin:/sbin
wait_for() { local d=$((SECONDS + $1)); shift; until "$@"; do (( SECONDS < d )) || return 1; sleep 1; done; }
# compute_status: the current_status of each compute resource; compute_up: all up.
compute_status() { curl -s http://127.0.0.1:8443/api/v2/status/resources | jq -r "[.[] | select(.group == \"compute\") | .current_status] | join(\" \")"; }
compute_up() { [ -n "$(compute_status)" ] && ! compute_status | grep -qv "^up\( up\)*$"; }
tok() { iri-test-issuer mint -keys /etc/iri/issuer-keys.json -iss http://127.0.0.1:8900 -aud https://iri.test -sub "$1" -ttl 1h; }
# api USER METHOD PATH [BODY]: the response body.
api() {
	local t; t=$(tok "$1")
	if [ -n "${4:-}" ]; then curl -s -X "$2" "http://127.0.0.1:8443/api/v2$3" -H "Authorization: Bearer $t" -H "Content-Type: application/json" --data "$4"
	else curl -s -X "$2" "http://127.0.0.1:8443/api/v2$3" -H "Authorization: Bearer $t"; fi
}
# api_raw USER METHOD PATH BODY [CURL-ARGS...]: the body, then HTTP_STATUS= and IDEM_REPLY= lines.
api_raw() {
	local u=$1 m=$2 p=$3 b=$4 t h; shift 4
	t=$(tok "$u"); h=$(mktemp)
	if [ -n "$b" ]; then curl -s -D "$h" -X "$m" "http://127.0.0.1:8443/api/v2$p" -H "Authorization: Bearer $t" -H "Content-Type: application/json" --data "$b" "$@"
	else curl -s -D "$h" -X "$m" "http://127.0.0.1:8443/api/v2$p" -H "Authorization: Bearer $t" "$@"; fi
	echo
	echo "HTTP_STATUS=$(sed -n "1s/^HTTP[^ ]* \([0-9]*\).*/\1/p" "$h")"
	echo "IDEM_REPLY=$(sed -n "s/^[Ii]dempotency-[Kk]ey-[Rr]eply: *\([a-z]*\).*/\1/p" "$h")"
	rm -f "$h"
}
'
# in ENV SCRIPT-FILE ARGS...: run an incontainer script as root in ENV's ce.
in_ce() {
	local env=$1 script=$2
	shift 2
	{ echo "$PRELUDE"; cat "$HERE/incontainer/$script"; } | dc "$env" exec -T ce bash -s -- "$@" 2>/dev/null
}
# sh_ce ENV: run stdin as root in ENV's ce, with the prelude.
sh_ce() {
	local env=$1
	shift
	{ echo "$PRELUDE"; cat; } | dc "$env" exec -T ce bash -s -- "$@"
}
kv() { printf '%s\n' "$2" | sed -n "s/^$1=//p" | head -1; }
kvall() { printf '%s\n' "$2" | sed -n "s/^$1=//p"; }
jqv() { jq -r "$1" <<<"$2" 2>/dev/null; }

build() {
	mkdir -p "$BUILD"
	local goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}  # the Docker host's, as GOARCH
	(cd "$REPO" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$BUILD/htcondor-iri" ./cmd/htcondor-iri &&
		GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$BUILD/iri-test-issuer" ./cmd/iri-test-issuer)
}

# env_up ENV RESOURCES [ROUTER_DEFAULTS]: start ENV, install htcondor-iri with
# the IDTOKENS drop-in, and wait until the server answers.
env_up() {
	local env=$1 resources=$2 rd=${3:-}
	(cd "$ENV_DIR/$env" && ROUTER_DEFAULTS=$rd docker compose -p "$(project "$env")" up -d --quiet-pull) >&2 || return 1
	local c
	c=$(dc "$env" ps -q ce)
	docker cp "$BUILD/htcondor-iri" "$c:/usr/sbin/htcondor-iri" &&
		docker cp "$BUILD/iri-test-issuer" "$c:/usr/local/bin/iri-test-issuer" &&
		{ (cd "$HERE/rootfs" && COPYFILE_DISABLE=1 tar -cf - .) | docker exec -i "$c" tar -xf - --no-same-owner --no-overwrite-dir -C /; } || return 1
	sh_ce "$env" "$resources" <<'EOF'
echo "IRI_TEST_COMPUTE_RESOURCES = $1" > /etc/condor-ce/config.d/96-iri-test-resources.conf
[ "$IRI_ROLE" = ce-slurm ] && echo "IRI_ACCOUNT_SOURCE = slurm" >> /etc/condor-ce/config.d/96-iri-test-resources.conf
cp /etc/iri/dropins/50-iri-idtokens.conf /etc/condor-ce/config.d/
chown root:root /usr/sbin/htcondor-iri /usr/local/bin/iri-test-issuer && chmod 755 /usr/sbin/htcondor-iri /usr/local/bin/iri-test-issuer /usr/local/sbin/iri-serve.sh
install -o condor -g condor -m 644 /dev/null /var/log/condor-ce/IriLog
wait_for 240 sh -c 'condor_ce_status -schedd -af Name 2>/dev/null | grep -q . && test -s /var/log/condor-ce/.htcondordb_address' || { echo "CE not ready" >&2; exit 1; }
if [ "$IRI_ROLE" = ce-slurm ]; then
	wait_for 240 sh -c '[ -e /run/iri-slurm-accounts.done ] && [ "$(sinfo -h -o %T 2>/dev/null | sort -u)" = idle ]' || { echo "Slurm not ready" >&2; exit 1; }
fi
pgrep -f "^/usr/local/bin/iri-test-[i]ssuer" >/dev/null ||
	setsid /usr/local/bin/iri-test-issuer serve -listen 127.0.0.1:8900 -keys /etc/iri/issuer-keys.json >/var/log/iri-issuer.log 2>&1 < /dev/null &
condor_ce_reconfig >/dev/null
# htcondordb reads its security settings at start only.
pkill -x htcondordb
wait_for 60 sh -c 'curl -s -o /dev/null http://127.0.0.1:8443/api/v2/facility' || { echo "htcondor-iri did not start" >&2; tail -20 /var/log/condor-ce/IriLog >&2; exit 1; }
wait_for 60 pgrep -x htcondordb >/dev/null
EOF
}
env_down() {
	[ "${KEEP_ENVS:-}" = 1 ] && return 0
	dc "$1" down -v >&2
}

spec() { jq -cn "$@"; }

# ---------------------------------------------------------------------------

phase_slurm() {
	env_up ce-slurm "debug short nosuch" "$CE_ROUTER_DEFAULTS" || { "$ENV_DIAG" iri-ce-slurm || true; emit setup ce-slurm FAIL "environment did not come up"; return; }
	sh_ce ce-slurm <<<'su alice -c "mkdir -p ~/iri/one ~/iri/two ~/iri/fail ~/iri/cancel ~/iri/held ~/iri/excl"' >/dev/null

	# Submit the jobs that run concurrently.
	local one two fail cancel held excl
	one=$(spec '{executable:"/bin/bash", arguments:["-c","printf \"[%s]\" \"$@\"; echo; pwd; echo \"FOO=$FOO\"; echo rel > rel.txt; echo to-stderr >&2; sleep 45","argv0","a b","c'"'"'d","$HOME","e(f)&g","h\"i"],
		directory:"/home/alice/iri/one", stdout_path:"out.txt", stderr_path:"/home/alice/iri/one/err.txt", name:"iri-one",
		environment:{FOO:"x $y \"z\""}, resources:{process_count:2, memory:524288000, exclusive_node_use:false},
		attributes:{duration:90, queue_name:"short", account:"alice-proj"}}')
	two=$(spec '{executable:"hostname", arguments:["-s"], launcher:"srun", directory:"/home/alice/iri/two", stdout_path:"out.txt", post_launch:"sleep 45",
		resources:{node_count:2, processes_per_node:2, memory:268435456, exclusive_node_use:false},
		attributes:{account:"iri-shared", duration:300}}')
	fail=$(spec '{executable:"/bin/sh", arguments:["-c","sleep 45; exit 3"], directory:"/home/alice/iri/fail", resources:{exclusive_node_use:false}}')
	cancel=$(spec '{executable:"/bin/sleep", arguments:["600"], directory:"/home/alice/iri/cancel", resources:{exclusive_node_use:false}}')
	held=$(spec '{executable:"/bin/true", directory:"/home/alice/iri/held", resources:{exclusive_node_use:false}, attributes:{account:"bob-proj"}}')
	excl=$(spec '{executable:"/bin/true", directory:"/home/alice/iri/excl"}')

	in_ce ce-slurm iri_job.sh alice short "$one" 300 > "$CACHE/one.out" &
	local p1=$!
	in_ce ce-slurm iri_job.sh alice debug "$two" 300 > "$CACHE/two.out" &
	local p2=$!
	in_ce ce-slurm iri_job.sh alice debug "$fail" 300 > "$CACHE/fail.out" &
	local p3=$!
	in_ce ce-slurm iri_job.sh alice debug "$cancel" 300 cancel > "$CACHE/cancel.out" &
	local p4=$!
	in_ce ce-slurm iri_job.sh alice debug "$held" 300 > "$CACHE/held.out" &
	local p5=$!
	in_ce ce-slurm iri_job.sh alice debug "$excl" 300 > "$CACHE/excl.out" &
	local p6=$!
	wait $p1 $p2 $p3 $p4 $p5 $p6

	local r
	# One node: every field reaches Slurm; arguments, environment, directory and output arrive exactly.
	r=$(cat "$CACHE/one.out")
	expect_eq one submit_status 200 "$(kv SUBMIT_STATUS "$r")"
	expect_match one states '^queued (active )?completed$' "$(kv STATES "$r")"
	expect_eq one exit_code 0 "$(jqv .status.exit_code "$(kv FINAL "$r")")"
	expect_eq one route Slurm_short "$(jqv .status.meta_data.route "$(kv FINAL "$r")")"
	expect_eq one sbatch "$(printf '%s\n' '-A alice-proj' '-t 2' '--mem=500' '-p short' '-n 2' '-N 1')" "$(kvall SBATCH "$r")"
	expect_eq one sacct "alice|alice-proj|short|1|2|500M|2|COMPLETED|0:0" "$(kv SACCT "$r")"
	expect_eq one source_ad "alice true 5" "$(kv SRC_AD "$r")"
	local files
	files=$(sh_ce ce-slurm <<'EOF'
cd /home/alice/iri/one
echo "OUT=$(stat -c %U out.txt) $(tr '\n' '|' < out.txt)"
echo "ERR=$(stat -c %U err.txt) $(cat err.txt)"
echo "REL=$(stat -c %U rel.txt 2>/dev/null || echo missing)"
EOF
)
	expect_eq one stdout_exact "alice [a b][c'd][\$HOME][e(f)&g][h\"i]|/home/alice/iri/one|FOO=x \$y \"z\"|" "$(kv OUT "$files")"
	expect_eq one stderr "alice to-stderr" "$(kv ERR "$files")"
	expect_eq one relative_file_in_directory alice "$(kv REL "$files")"

	# Two nodes: HostNumber through the changed route.
	r=$(cat "$CACHE/two.out")
	expect_eq two submit_status 200 "$(kv SUBMIT_STATUS "$r")"
	expect_match two states '^queued (active )?completed$' "$(kv STATES "$r")"
	expect_eq two sbatch "$(printf '%s\n' '-A iri-shared' '-t 5' '--mem=256' '-p debug' '-n 4' '--ntasks-per-node 2')" "$(kvall SBATCH "$r")"
	expect_eq two sacct "alice|iri-shared|debug|2|4|256M|5|COMPLETED|0:0" "$(kv SACCT "$r")"
	expect_eq two memory_per_node_total 512M "$(kv ALLOCMEM "$r")"
	expect_eq two nodelist 'c[1-2]' "$(kv NODES "$r")"
	expect_eq two srun_ran_on_both_nodes "c1 c1 c2 c2" "$(sh_ce ce-slurm <<<'sort /home/alice/iri/two/out.txt | tr "\n" " " | sed "s/ $//"')"

	# Non-zero exit.
	r=$(cat "$CACHE/fail.out")
	# A short job can go from queued to its end between polls; the exit
	# code and sacct show it ran.
	expect_match fail states '^queued (active )?failed$' "$(kv STATES "$r")"
	expect_eq fail exit_code 3 "$(jqv .status.exit_code "$(kv FINAL "$r")")"
	expect_eq fail sacct_state "FAILED|3:0" "$(kv SACCT "$r" | cut -d'|' -f8-)"

	# Cancel once active: removed in the CE, scancel'd in Slurm.
	r=$(cat "$CACHE/cancel.out")
	expect_eq cancel cancel_status 204 "$(kv CANCEL_STATUS "$r")"
	expect_eq cancel states "queued active canceled" "$(kv STATES "$r")"
	local cbid
	cbid=$(sh_ce ce-slurm "$(kv JOB "$r")" <<'EOF'
gid=$(condor_ce_history -const "RoutedFromJobId == \"$1\"" -limit 1 -af GridJobId; condor_ce_q -const "RoutedFromJobId == \"$1\"" -af GridJobId)
bid=$(awk '{print $4}' <<<"$gid" | head -1); bid=${bid##*/}
wait_for 60 sh -c "sacct -n -X -P -j $bid -o State | grep -q CANCELLED"
echo "$(sacct -n -X -P -j "$bid" -o State | head -1)"
EOF
)
	expect_match cancel sacct_cancelled '^CANCELLED' "$cbid"
	# Canceling again after the end is a no-op, not an error.
	expect_eq cancel cancel_after_end 204 "$(sh_ce ce-slurm "$(kv RID "$r")" "$(kv JOB "$r")" <<<'api_raw alice DELETE "/compute/cancel/$1/$2" "" | sed -n "s/^HTTP_STATUS=//p"')"

	# A job Slurm refuses (an account alice may not charge) reads held with Slurm's reason.
	r=$(cat "$CACHE/held.out")
	expect_eq held state held "$(jqv .status.state "$(kv FINAL "$r")")"
	expect_match held message 'Invalid account' "$(jqv .status.message "$(kv FINAL "$r")")"
	sh_ce ce-slurm "$(kv RID "$r")" "$(kv JOB "$r")" <<<'api alice DELETE "/compute/cancel/$1/$2" >/dev/null' >/dev/null

	# exclusive_node_use defaults to true: whole nodes.
	r=$(cat "$CACHE/excl.out")
	expect_eq excl state completed "$(jqv .status.state "$(kv FINAL "$r")")"
	expect_match excl sbatch_exclusive '^--exclusive$' "$(kvall SBATCH "$r")"

	# No route for the queue: 422 naming queue_name, and nothing is queued.
	r=$(in_ce ce-slurm iri_job.sh alice nosuch "$(spec '{executable:"/bin/true", directory:"/home/alice/iri"}')" 10 nowait)
	local queued
	queued=$(sh_ce ce-slurm <<<'{ condor_ce_q -allusers -const "queue =?= \"nosuch\"" -af ClusterId; condor_ce_history -const "queue =?= \"nosuch\"" -af ClusterId; } | wc -l | tr -d " "')
	expect_eq route no_route_status 422 "$(kv SUBMIT_STATUS "$r")"
	expect_match route no_route_detail 'attributes.queue_name: no route on this HTCondor-CE accepts the job \(queue "nosuch"; routes: Slurm_debug, Slurm_short\)' "$(jqv .detail "$(kv SUBMIT_BODY "$r")")"
	expect_eq route nothing_queued 0 "$queued"

	# Refusals before anything reaches the schedd.
	r=$(in_ce ce-slurm iri_job.sh alice debug "$(spec '{executable:"/bin/true", directory:"/tmp"}')" 10 nowait)
	expect_eq refuse directory_outside_roots 422 "$(kv SUBMIT_STATUS "$r")"
	r=$(in_ce ce-slurm iri_job.sh alice debug "$(spec '{executable:"/bin/true", directory:"/home/alice", container:{image:"x"}}')" 10 nowait)
	expect_eq refuse container 501 "$(kv SUBMIT_STATUS "$r")"
	r=$(in_ce ce-slurm iri_job.sh alice debug "$(spec '{executable:"/bin/true", directory:"/home/alice", attributes:{queue_name:"short"}}')" 10 nowait)
	expect_eq refuse queue_of_another_resource 422 "$(kv SUBMIT_STATUS "$r")"

	# Ownership: bob sees none of alice's jobs, alice sees her own.
	local rid jid
	r=$(cat "$CACHE/one.out")
	rid=$(kv RID "$r")
	jid=$(kv JOB "$r")
	local own
	own=$(sh_ce ce-slurm "$rid" "$jid" "$(kv RID "$(cat "$CACHE/two.out")")" <<'EOF'
echo "BOB_GET=$(api_raw bob GET "/compute/status/$1/$2" "" | sed -n 's/^HTTP_STATUS=//p')"
echo "BOB_CANCEL=$(api_raw bob DELETE "/compute/cancel/$1/$2" "" | sed -n 's/^HTTP_STATUS=//p')"
echo "BOB_LIST=$(api bob POST "/compute/status/$3?historical=true" | jq -c '[.[].id]')"
echo "ALICE_GET=$(api_raw alice GET "/compute/status/$1/$2" "" | sed -n 's/^HTTP_STATUS=//p')"
echo "ALICE_LIST=$(api alice POST "/compute/status/$1?historical=false" | jq -c --arg j "$2" '[.[] | select(.id == $j) | .status.state]')"
echo "ALICE_LIST_ALL=$(api alice POST "/compute/status/$3?historical=true" | jq 'length')"
echo "ALICE_LIST_FILTER=$(api alice POST "/compute/status/$3?historical=true" '{"state":"failed"}' | jq -c '[.[].status.state] | unique')"
echo "ALICE_SPEC=$(api alice GET "/compute/status/$1/$2?include_spec=true" | jq -r '.job_spec.name')"
EOF
)
	expect_eq owner bob_get_404 404 "$(kv BOB_GET "$own")"
	expect_eq owner bob_cancel_404 404 "$(kv BOB_CANCEL "$own")"
	expect_eq owner bob_list_empty '[]' "$(kv BOB_LIST "$own")"
	expect_eq owner alice_get_200 200 "$(kv ALICE_GET "$own")"
	expect_eq owner alice_list_recent_finished '["completed"]' "$(kv ALICE_LIST "$own")"
	# debug: two, fail, cancel, held, excl.
	expect_eq owner alice_list_historical_debug 5 "$(kv ALICE_LIST_ALL "$own")"
	expect_eq owner job_spec_round_trip iri-one "$(kv ALICE_SPEC "$own")"
	expect_eq owner list_filter_state '["failed"]' "$(kv ALICE_LIST_FILTER "$own")"

	# Idempotency: a replay is a hit on the same job; another body with the key is 422.
	local k=iri-ce-$RANDOM$RANDOM b1 b2 i1 i2 i3
	b1=$(spec '{executable:"/bin/true", directory:"/home/alice/iri", name:"idem", resources:{exclusive_node_use:false}}')
	b2=$(spec '{executable:"/bin/false", directory:"/home/alice/iri", name:"idem", resources:{exclusive_node_use:false}}')
	i1=$(in_ce ce-slurm iri_job.sh alice debug "$b1" 10 nowait "$k")
	i2=$(in_ce ce-slurm iri_job.sh alice debug "$b1" 10 nowait "$k")
	i3=$(in_ce ce-slurm iri_job.sh alice debug "$b2" 10 nowait "$k")
	expect_eq idem first "200 miss" "$(kv SUBMIT_STATUS "$i1") $(kv SUBMIT_IDEM "$i1")"
	expect_eq idem replay_hit "200 hit $(kv JOB "$i1")" "$(kv SUBMIT_STATUS "$i2") $(kv SUBMIT_IDEM "$i2") $(kv JOB "$i2")"
	expect_eq idem other_body_422 422 "$(kv SUBMIT_STATUS "$i3")"
	expect_eq idem one_job_with_key 1 "$(sh_ce ce-slurm "$k" <<<'(c="IdempotencyKey == \"$1\" && RoutedFromJobId =?= undefined"; condor_ce_q -const "$c" -af ClusterId; condor_ce_history -const "$c" -af ClusterId) | sort -u | wc -l')"

	# The schedd saw alice herself on every submit, by IDTOKEN.
	local auth
	auth=$(sh_ce ce-slurm <<'EOF'
echo "QMGMT_ALICE=$(grep -c 'QMGMT_WRITE_CMD) from alice@users.htcondor.org' /var/log/condor-ce/SchedLog)"
echo "QMGMT_IRI=$(grep -c 'QMGMT_WRITE_CMD) from iri@' /var/log/condor-ce/SchedLog)"
echo "IDTOKENS_ALICE=$(grep -c 'AuthMethod=IDTOKENS, AuthId=alice@users.htcondor.org' /var/log/condor-ce/SchedLog)"
EOF
)
	expect_match auth schedd_qmgmt_from_alice '^[1-9][0-9]*$' "$(kv QMGMT_ALICE "$auth")"
	expect_eq auth no_qmgmt_as_service 0 "$(kv QMGMT_IRI "$auth")"
	emit auth idtokens INFO "SchedLog AuthMethod=IDTOKENS for alice: $(kv IDTOKENS_ALICE "$auth") connections; QMGMT_WRITE_CMD from alice: $(kv QMGMT_ALICE "$auth")"

	# Accounts from Slurm: alice's associations, and iri-shared's node limit
	# (GrpTRESMins node=6000) as 100 node-hours.
	local acct
	acct=$(sh_ce ce-slurm <<'EOF'
echo "ALICE_PROJECTS=$(api alice GET /account/projects | jq -c '[.[].id]')"
echo "BOB_PROJECTS=$(api bob GET /account/projects | jq -c '[.[].id]')"
echo "SHARED_ALLOC=$(api alice GET /account/projects/iri-shared/project_allocations | jq -c '[.[].entries[] | {allocation, unit}]')"
echo "OWN_ALLOC=$(api alice GET /account/projects/alice-proj/project_allocations | jq -c 'length')"
echo "BOB_SHARED=$(api_raw bob GET /account/projects/iri-shared/project_allocations "" | sed -n 's/^HTTP_STATUS=//p')"
EOF
)
	expect_eq account alice_projects '["alice-proj","iri-shared"]' "$(kv ALICE_PROJECTS "$acct")"
	expect_eq account bob_projects '["bob-proj"]' "$(kv BOB_PROJECTS "$acct")"
	expect_eq account node_limit_allocation '[{"allocation":100,"unit":"urn:doe-iri:allocation:compute:node-hours"}]' "$(kv SHARED_ALLOC "$acct")"
	expect_eq account no_limit_no_allocation 0 "$(kv OWN_ALLOC "$acct")"
	expect_eq account not_a_member_404 404 "$(kv BOB_SHARED "$acct")"

	# The compute status probe: a CE has no execute slots of its own, and its
	# schedd takes tokens only at READ and WRITE.
	expect_eq status compute_up "up up up" "$(sh_ce ce-slurm <<<'wait_for 90 compute_up >/dev/null 2>&1; compute_status')"

	# Timing of the 1-node job, for the report.
	emit one timing INFO "states seen: $(kv STATES "$(cat "$CACHE/one.out")"); batch id $(kv BATCHID "$(cat "$CACHE/one.out")")"
	env_down ce-slurm
}

phase_packaged() {
	env_up ce-slurm "debug short nosuch" "" || { "$ENV_DIAG" iri-ce-slurm || true; emit setup ce-slurm-packaged FAIL "environment did not come up"; return; }
	sh_ce ce-slurm <<<'su alice -c "mkdir -p ~/iri/p1 ~/iri/p2"' >/dev/null
	local r
	# Whole nodes need -N, which the packaged routes fix at 1.
	r=$(in_ce ce-slurm iri_job.sh alice debug "$(spec '{executable:"/bin/true", directory:"/home/alice/iri/p1", resources:{node_count:2}}')" 10 nowait)
	expect_eq packaged exclusive_two_nodes_501 501 "$(kv SUBMIT_STATUS "$r")"
	expect_match packaged exclusive_two_nodes_detail 'resources.node_count: route Slurm_debug .* does not pass a node count' "$(jqv .detail "$(kv SUBMIT_BODY "$r")")"
	# Processes uneven across nodes need -N too.
	r=$(in_ce ce-slurm iri_job.sh alice debug "$(spec '{executable:"/bin/true", directory:"/home/alice/iri/p1", resources:{node_count:2, process_count:3, exclusive_node_use:false}}')" 10 nowait)
	expect_eq packaged uneven_two_nodes_501 501 "$(kv SUBMIT_STATUS "$r")"
	# Shared nodes with even processes go as --ntasks-per-node.
	r=$(in_ce ce-slurm iri_job.sh alice debug "$(spec '{executable:"hostname", arguments:["-s"], launcher:"srun", directory:"/home/alice/iri/p2", stdout_path:"out.txt", resources:{node_count:2, exclusive_node_use:false}}')" 300)
	expect_eq packaged even_two_nodes_completed completed "$(jqv .status.state "$(kv FINAL "$r")")"
	expect_eq packaged even_two_nodes_sbatch "$(printf '%s\n' '-t 4320' '--mem=2000' '-p debug' '-n 2' '--ntasks-per-node 1')" "$(kvall SBATCH "$r")"
	expect_eq packaged even_two_nodes_ran "c1 c2" "$(sh_ce ce-slurm <<<'sort /home/alice/iri/p2/out.txt | tr "\n" " " | sed "s/ $//"')"
	r=$(in_ce ce-slurm iri_job.sh alice debug "$(spec '{executable:"/bin/true", directory:"/home/alice/iri/p1", resources:{node_count:1, exclusive_node_use:false}}')" 300)
	expect_eq packaged one_node_completed completed "$(jqv .status.state "$(kv FINAL "$r")")"
	expect_eq packaged one_node_sbatch_N '-N 1' "$(kvall SBATCH "$r" | grep -- '^-N')"
	env_down ce-slurm
}

phase_condor() {
	env_up ce-condor "pool" || { "$ENV_DIAG" iri-ce-condor || true; emit setup ce-condor FAIL "environment did not come up"; return; }
	sh_ce ce-condor <<<'su alice -c "mkdir -p ~/iri/c1"' >/dev/null
	local r files
	r=$(in_ce ce-condor iri_job.sh alice pool "$(spec '{executable:"/bin/sh", arguments:["-c","echo hello from $(hostname -s) as $(id -un); pwd"], directory:"/home/alice/iri/c1", stdout_path:"out.txt", resources:{exclusive_node_use:false}}')" 300)
	expect_eq condor submit_status 200 "$(kv SUBMIT_STATUS "$r")"
	expect_match condor states '^queued (active )?completed$' "$(kv STATES "$r")"
	expect_eq condor exit_code 0 "$(jqv .status.exit_code "$(kv FINAL "$r")")"
	expect_match condor routed_job_id '^[0-9]+\.[0-9]+$' "$(jqv .status.meta_data.routed_job_id "$(kv FINAL "$r")")"
	expect_eq condor no_batch_id "" "$(kv BATCHID "$r")"
	files=$(sh_ce ce-condor <<<'echo "OUT=$(stat -c %U /home/alice/iri/c1/out.txt) $(tr "\n" "|" < /home/alice/iri/c1/out.txt)"')
	expect_eq condor stdout "alice hello from ce as alice|/home/alice/iri/c1|" "$(kv OUT "$files")"
	env_down ce-condor
}

CACHE=$REPO/.cache/integration-ce
mkdir -p "$CACHE"
build || { echo "build failed" >&2; exit 1; }
if [ $# -eq 0 ]; then phases=(slurm condor); else phases=("$@"); fi
expected=0
for p in "${phases[@]}"; do
	case "$p" in
	slurm | packaged | condor) expected=$((expected + $(expected_checks "$p"))); "phase_$p" ;;
	*) echo "unknown phase $p" >&2; exit 2 ;;
	esac
done
jq -cn --argjson e "$expected" --argjson r "$FT_CHECKS" --argjson p "$FT_PASS" --argjson f "$FT_FAIL" --argjson i "$FT_INFO" \
	--arg phases "${phases[*]}" '{summary:true, phases:$phases, expected:$e, ran:$r, passed:$p, failed:$f, info:$i}'
[ "$FT_FAIL" -eq 0 ] && [ "$FT_CHECKS" -eq "$expected" ]
