#!/usr/bin/env bash
# HTCondor-CE first tests for htcondor-iri, run against the
# ce-condor and ce-slurm environments in test/env.
#
#   run.sh [PHASE...]     PHASE: condor | slurm | route   (default: all three)
#
#   condor  ce-condor: a (ScheddSync), b (IDTOKENS drop-in), c (local universe),
#           d (route check)
#   slurm   ce-slurm with the packaged router defaults: a (ScheddSync, BLAHP
#           routes), d (route check), e (output delivery), f (batch fidelity),
#           plus the route-change baseline jobs
#   route   ce-slurm with CE_ROUTER_DEFAULTS (the htcondor-ce change): the same
#           jobs again; asserts -N/-A/--gres and that jobs without HostNumber
#           produce the same #SBATCH lines as the baseline
#
# Output: one JSON object per line (lib.sh), then a summary line. Exit status
# is non-zero if any check failed or the number of checks run differs from the
# number expected for the phases selected.
#
# Environment:
#   CE_ROUTER_DEFAULTS  01-ce-router-defaults.conf under test (route phase).
#                       Default: test/env/ce-slurm/config/router-defaults.route-attrs.
#   FT_KEEP_ENVS=1      leave the environments running afterwards.

set -uo pipefail
. "$(dirname "$0")/lib.sh"
ENV_DIAG="$(cd "$(dirname "$0")/../../lib" && pwd)/env_diag.sh"

CACHE=$FT_DIR/../../../.cache/firsttests-ce
mkdir -p "$CACHE"
: "${CE_ROUTER_DEFAULTS:=$ENV_DIR/ce-slurm/config/router-defaults.route-attrs}"

# Checks each phase runs (INFO lines are not counted).
expected_checks() { case $1 in condor) echo 29 ;; slurm) echo 25 ;; route) echo 10 ;; esac; }

inc() { cat "$FT_DIR/incontainer/$1"; }
# run_in ENV USER SCRIPT ARGS...: prelude + incontainer/SCRIPT as USER in ENV's ce.
run_in() {
	local env=$1 user=$2 script=$3
	shift 3
	{ echo "$CX_PRELUDE"; inc "$script"; } | cx "$env" "$user" "$@" 2>/dev/null
}
# root_in ENV: run a script from stdin as root, with the prelude.
root_in() {
	local env=$1
	shift
	{ echo "$CX_PRELUDE"; cat; } | cx "$env" root "$@"
}
kv() { printf '%s\n' "$2" | sed -n "s/^$1=//p" | head -1; }
kvall() { printf '%s\n' "$2" | sed -n "s/^$1=//p"; }

env_up() { # ENV [ROUTER_DEFAULTS]
	local env=$1 rd=${2:-}
	(cd "$ENV_DIR/$env" && ROUTER_DEFAULTS=$rd docker compose up -d --build --quiet-pull) >&2 || return 1
	root_in "$env" <<'EOF'
wait_for 240 sh -c 'condor_ce_status -schedd -af Name 2>/dev/null | grep -q . && test -s /var/log/condor-ce/.htcondordb_address' || { echo "CE not ready" >&2; exit 1; }
if [ "$IRI_ROLE" = ce-slurm ]; then
	wait_for 240 sh -c '[ -e /run/iri-slurm-accounts.done ] && [ "$(sinfo -h -o %T 2>/dev/null | sort -u)" = idle ]' || { echo "Slurm not ready" >&2; exit 1; }
fi
EOF
}
env_down() {
	[ "${FT_KEEP_ENVS:-}" = 1 ] && return 0
	(cd "$ENV_DIR/$1" && docker compose down -v) >&2
}

# ---------------------------------------------------------------------------
# a. ScheddSync on a CE
# ---------------------------------------------------------------------------

# test_a_condor: a source job routed to the HTCondor pool. The routed job lives
# in the pool's schedd, not the CE's.
test_a_condor() {
	local out src
	out=$(run_in ce-condor alice condor_job.sh a vanilla '+IriJob = true')
	src=$(kv SRC "$out")
	out=$(root_in ce-condor "$src" <<'EOF'
src=$1
dbq() { CONDOR_CONFIG=/etc/condor-ce/condor_config htcondordb-cli -format json -e "$1"; }
# The mirror's live jobs table sees the queued source job.
wait_for 60 sh -c "CONDOR_CONFIG=/etc/condor-ce/condor_config htcondordb-cli -format json -e 'SELECT Key FROM jobs WHERE ClusterId == $src' | grep -q ." && echo "MIRROR_QUEUED=yes" || echo "MIRROR_QUEUED=no"
wait_log 300 /home/alice/ft/a/job.log || echo "WAIT_TIMEOUT=1"
wait_for 60 sh -c "CONDOR_CONFIG=/etc/condor-ce/condor_config htcondordb-cli -format json -e 'SELECT ClusterId FROM history WHERE ClusterId == $src' | grep -q ." || echo "HIST_TIMEOUT=1"
echo "HIST_SRC=$(dbq "SELECT ClusterId, JobUniverse, JobStatus, ExitCode, Owner, IriJob, RoutedToJobId FROM history WHERE ClusterId == $src")"
echo "CE_ROUTED_ROWS=$( (dbq "SELECT ClusterId FROM jobs WHERE RoutedFromJobId == \"$src.0\""; dbq "SELECT ClusterId FROM history WHERE RoutedFromJobId == \"$src.0\"") | grep -c .)"
# The routed copy, in the pool schedd (queue or history).
echo "POOL_ROUTED=$( (condor_q -allusers -const "RoutedFromJobId == \"$src.0\"" -af ClusterId Owner IriJob; condor_history -const "RoutedFromJobId == \"$src.0\"" -af ClusterId Owner IriJob) | head -1)"
EOF
)
	local hist routed_to pool
	hist=$(kv HIST_SRC "$out")
	expect_eq a condor.mirror_sees_queued_source yes "$(kv MIRROR_QUEUED "$out")"
	expect_eq a condor.history_has_source "4 0 5 alice true" \
		"$(jq -r '"\(.JobStatus) \(.ExitCode) \(.JobUniverse) \(.Owner) \(.IriJob)"' <<<"$hist" 2>/dev/null)"
	routed_to=$(jq -r .RoutedToJobId <<<"$hist" 2>/dev/null)
	expect_match a condor.source_has_RoutedToJobId '^[0-9]+\.[0-9]+$' "$routed_to"
	pool=$(kv POOL_ROUTED "$out")
	expect_eq a condor.routed_job_in_pool_schedd "${routed_to%.0} alice true" "$pool"
	expect_eq a condor.routed_job_not_in_ce_mirror 0 "$(kv CE_ROUTED_ROWS "$out")"
	emit a condor.where_routed_jobs_live INFO "HTCondor route: the routed job ($routed_to) is in the pool schedd, not the CE schedd; the CE mirror holds only the source job, whose RoutedToJobId names the pool job"
}

# test_a_slurm: a source job routed to Slurm through BLAHP. Source and routed
# (grid universe) jobs share the CE schedd, so the mirror holds both.
test_a_slurm() { # uses the job from test_e (OUT_E)
	local src=$1 routed=$2
	local out
	out=$(root_in ce-slurm "$src" "$routed" <<'EOF'
src=${1%.0} routed=${2%.0}
dbq() { CONDOR_CONFIG=/etc/condor-ce/condor_config htcondordb-cli -format json -e "$1"; }
wait_for 60 sh -c "CONDOR_CONFIG=/etc/condor-ce/condor_config htcondordb-cli -format json -e 'SELECT ClusterId FROM history WHERE ClusterId == $routed' | grep -q ." || echo "HIST_TIMEOUT=1"
echo "HIST_SRC=$(dbq "SELECT JobUniverse, JobStatus, Owner, IriJob, RoutedToJobId, RoutedFromJobId FROM history WHERE ClusterId == $src")"
echo "HIST_ROUTED=$(dbq "SELECT JobUniverse, JobStatus, Owner, IriJob, RoutedToJobId, RoutedFromJobId, GridJobId FROM history WHERE ClusterId == $routed")"
EOF
)
	local hs hr
	hs=$(kv HIST_SRC "$out")
	hr=$(kv HIST_ROUTED "$out")
	expect_eq a slurm.history_source "5 4 alice true $routed null" \
		"$(jq -r '"\(.JobUniverse) \(.JobStatus) \(.Owner) \(.IriJob) \(.RoutedToJobId) \(.RoutedFromJobId)"' <<<"$hs" 2>/dev/null)"
	expect_eq a slurm.history_routed "9 4 alice true null $src" \
		"$(jq -r '"\(.JobUniverse) \(.JobStatus) \(.Owner) \(.IriJob) \(.RoutedToJobId) \(.RoutedFromJobId)"' <<<"$hr" 2>/dev/null)"
	expect_match a slurm.routed_GridJobId_has_batch_id '^batch slurm [^ ]+ slurm/[0-9]+/[0-9]+$' "$(jq -r .GridJobId <<<"$hr" 2>/dev/null)"
}

# test_a_slurm_queue: while a BLAHP job runs, the mirror's jobs table holds both
# the source and the routed job.
test_a_slurm_queue() {
	local out src
	out=$(run_in ce-slurm alice condor_job.sh a-queue vanilla $'+IriJob = true\n+maxWallTime = 5')
	src=$(kv SRC "$out")
	out=$(root_in ce-slurm "$src" <<'EOF'
src=$1
both() { [ "$(CONDOR_CONFIG=/etc/condor-ce/condor_config htcondordb-cli -format json -e "SELECT ClusterId FROM jobs WHERE ClusterId == $src || RoutedFromJobId == \"$src.0\"" | grep -c .)" = 2 ]; }
wait_for 120 both && echo "MIRROR_BOTH=yes" || echo "MIRROR_BOTH=no"
echo "ROWS=$(CONDOR_CONFIG=/etc/condor-ce/condor_config htcondordb-cli -format json -e "SELECT ClusterId, JobUniverse, RoutedToJobId, RoutedFromJobId, IriJob FROM jobs WHERE ClusterId == $src || RoutedFromJobId == \"$src.0\"" | jq -sc .)"
wait_log 300 /home/alice/ft/a-queue/job.log || echo "WAIT_TIMEOUT=1"
EOF
)
	expect_eq a slurm.mirror_jobs_has_source_and_routed yes "$(kv MIRROR_BOTH "$out")"
	expect_eq a slurm.mirror_jobs_both_IriJob "true true" "$(kv ROWS "$out" | jq -r '[.[].IriJob|tostring]|join(" ")' 2>/dev/null)"
}

# ---------------------------------------------------------------------------
# b. IDTOKENS drop-in on a CE
# ---------------------------------------------------------------------------

test_b() {
	local out
	out=$(root_in ce-condor <<'EOF'
export CONDOR_CONFIG=/etc/condor-ce/condor_config
log=/var/log/condor-ce/SchedLog
dropin=/etc/condor-ce/config.d/50-iri-idtokens.conf
schedd_methods() { condor_ce_config_val -schedd SCHEDD.SEC_WRITE_AUTHENTICATION_METHODS 2>/dev/null; }
# The IDTOKEN the server would mint: sub = alice@UID_DOMAIN, the CE's own signing key.
uid_domain=$(condor_ce_config_val UID_DOMAIN)
install -d -o iri -m 700 /home/iri/tokens
condor_token_create -identity "alice@$uid_domain" -lifetime 600 > /home/iri/tokens/alice
chown iri /home/iri/tokens/alice && chmod 600 /home/iri/tokens/alice
echo "TOKEN_SUB=$(cut -d. -f2 /home/iri/tokens/alice | base64 -d 2>/dev/null | jq -r .sub)"
cat > /home/iri/idt.sub <<EOS
universe = vanilla
executable = /bin/sh
arguments = "-c id"
initialdir = /tmp
output = idt.\$(Cluster).out
error = idt.\$(Cluster).err
skip_filechecks = true
+IriJob = true
queue
EOS
chown iri /home/iri/idt.sub
# submit_as_iri METHODS: submit from the OS user `iri` with only METHODS offered.
submit_as_iri() {
	su iri -c "_condor_SEC_CLIENT_AUTHENTICATION_METHODS=$1 _condor_SEC_TOKEN_DIRECTORY=/home/iri/tokens condor_ce_submit /home/iri/idt.sub" 2>&1
}

# --- negative: CE defaults (no drop-in)
rm -f "$dropin"; condor_ce_reconfig >/dev/null
wait_for 60 sh -c '! condor_ce_config_val -schedd SCHEDD.SEC_WRITE_AUTHENTICATION_METHODS | grep -q IDTOKENS'
echo "NEG_METHODS=$(schedd_methods)"
mark=$(wc -l < $log)
neg=$(submit_as_iri IDTOKENS)
echo "NEG_OUT=$(tr '\n' ' ' <<<"$neg")"
echo "NEG_LOG=$(tail -n +$((mark + 1)) $log | grep -m1 -o 'DC_AUTHENTICATE: no auth methods.*')"

# --- positive: the drop-in
cp /etc/iri/dropins/50-iri-idtokens.conf "$dropin"; condor_ce_reconfig >/dev/null
wait_for 60 sh -c 'condor_ce_config_val -schedd SCHEDD.SEC_WRITE_AUTHENTICATION_METHODS | grep -q IDTOKENS'
echo "POS_METHODS=$(schedd_methods)"
echo "POS_READ_METHODS=$(condor_ce_config_val -schedd SCHEDD.SEC_READ_AUTHENTICATION_METHODS)"
mark=$(wc -l < $log)
pos=$(submit_as_iri IDTOKENS)
echo "POS_OUT=$(tr '\n' ' ' <<<"$pos")"
c=$(sed -n 's/.* submitted to cluster \([0-9]*\)\./\1/p' <<<"$pos")
echo "POS_CLUSTER=$c"
new=$(tail -n +$((mark + 1)) $log)
echo "POS_AUTH=$(grep -m1 -o 'AuthMethod=IDTOKENS, AuthId=[^,]*, CondorId=alice@[^ ]*' <<<"$new")"
echo "POS_CMD=$(grep -m1 -o 'command 111[12] (QMGMT_WRITE_CMD) from alice@[^ ]*' <<<"$new")"
echo "POS_FS_FOR_IRI=$(grep -c 'CondorId=iri@' <<<"$new")"
# READ with IDTOKENS only.
su iri -c "_condor_SEC_CLIENT_AUTHENTICATION_METHODS=IDTOKENS _condor_SEC_TOKEN_DIRECTORY=/home/iri/tokens condor_ce_q -allusers -af ClusterId" >/dev/null 2>&1
echo "POS_READ=rc=$?"
if [ -n "$c" ]; then
	done_() { [ -n "$(condor_ce_history $c -limit 1 -af JobStatus)" ]; }
	wait_for 180 done_ || echo "POS_TIMEOUT=1"
	echo "POS_JOB=$(condor_ce_history $c -limit 1 -af Owner User JobStatus ExitCode)"
	echo "POS_RAN_AS=$(stat -c %U /tmp/idt.$c.out 2>/dev/null) $(cat /tmp/idt.$c.out 2>/dev/null)"
fi

# --- why FS must be removed: with FS offered first, the same submit is iri's.
mark=$(wc -l < $log)
fs=$(submit_as_iri FS,IDTOKENS)
c2=$(sed -n 's/.* submitted to cluster \([0-9]*\)\./\1/p' <<<"$fs")
echo "FSFIRST_OWNER=$(condor_ce_q $c2 -af Owner)"
echo "FSFIRST_AUTH=$(tail -n +$((mark + 1)) $log | grep -m1 -o 'AuthMethod=[A-Z]*, AuthId=[^,]*, CondorId=[^ ]*')"
[ -n "$c2" ] && condor_ce_rm $c2 >/dev/null

# Leave the CE at its defaults.
rm -f "$dropin"; condor_ce_reconfig >/dev/null
EOF
)
	expect_eq b token.sub alice@users.htcondor.org "$(kv TOKEN_SUB "$out")"
	expect_nomatch b neg.schedd_write_methods_default IDTOKENS "$(kv NEG_METHODS "$out")"
	expect_match b neg.submit_refused 'Failed to connect to local queue manager|No auth methods' "$(kv NEG_OUT "$out")"
	expect_match b neg.schedd_log_no_auth_methods 'no auth methods' "$(kv NEG_LOG "$out")"
	expect_match b pos.schedd_write_methods 'IDTOKENS' "$(kv POS_METHODS "$out")"
	expect_match b pos.submit_accepted '1 job\(s\) submitted to cluster [0-9]+' "$(kv POS_OUT "$out")"
	expect_match b pos.dcommand_auth_idtokens_alice 'AuthMethod=IDTOKENS, .*CondorId=alice@users.htcondor.org' "$(kv POS_AUTH "$out")"
	expect_match b pos.dcommand_qmgmt_from_alice 'QMGMT_WRITE_CMD\) from alice@users.htcondor.org' "$(kv POS_CMD "$out")"
	expect_eq b pos.no_fs_identity_for_iri 0 "$(kv POS_FS_FOR_IRI "$out")"
	expect_eq b pos.read_with_idtokens rc=0 "$(kv POS_READ "$out")"
	expect_eq b pos.job_owner_alice "alice alice@users.htcondor.org 4 0" "$(kv POS_JOB "$out")"
	expect_match b pos.job_ran_as_alice '^alice uid=20001\(alice\)' "$(kv POS_RAN_AS "$out")"
	emit b fs_first INFO "client offering FS,IDTOKENS from OS user iri: Owner=$(kv FSFIRST_OWNER "$out"); $(kv FSFIRST_AUTH "$out")"
}

# ---------------------------------------------------------------------------
# c. Local universe for task jobs
# ---------------------------------------------------------------------------

test_c() {
	local out no yes
	# This phase tests the mechanism with a script job, so it sets the rule it
	# tests; the environment's own rule admits only htcondor-iri fsop jobs
	# (the integration suites cover that one).
	root_in ce-condor <<'EOF' >/dev/null
echo 'START_LOCAL_UNIVERSE = IriTask =?= true' > /etc/condor-ce/config.d/99-ft-local-universe.conf
condor_ce_reconfig >/dev/null
wait_for 60 sh -c '[ "$(condor_ce_config_val -schedd START_LOCAL_UNIVERSE)" = "IriTask =?= true" ]'
EOF
	# The job without IriTask goes in first, so the IriTask job finishing proves
	# the schedd has evaluated START_LOCAL_UNIVERSE for both.
	out=$(run_in ce-condor alice condor_job.sh c-plain local '')
	no=$(kv SRC "$out")
	out=$(run_in ce-condor alice condor_job.sh c-task local '+IriTask = true')
	yes=$(kv SRC "$out")
	out=$(root_in ce-condor "$no" "$yes" <<'EOF'
no=$1 yes=$2
echo "START_LOCAL_UNIVERSE=$(condor_ce_config_val -schedd START_LOCAL_UNIVERSE)"
wait_log 120 /home/alice/ft/c-task/job.log || echo "WAIT_TIMEOUT=1"
echo "TASK_JOB=$(condor_ce_history $yes -limit 1 -af JobUniverse JobStatus ExitCode Owner)"
echo "TASK_OUT=$(stat -c %U /home/alice/ft/c-task/job.out) $(cat /home/alice/ft/c-task/job.out)"
echo "TASK_HELD=$(grep -c 'Job was held' /home/alice/ft/c-task/job.log)"
echo "PLAIN_JOB=$(condor_ce_q $no -af JobUniverse JobStatus NumJobStarts)"
echo "PLAIN_STARTED=$(grep -c 'Job executing' /home/alice/ft/c-plain/job.log)"
# The router's SYSTEM_PERIODIC_HOLD as shipped, evaluated as a ClassAd expression.
expr=$(condor_ce_config_val SYSTEM_PERIODIC_HOLD)
echo "SPH_PARSES=$(classad_eval "$expr" >/dev/null 2>&1 && echo yes || echo no)"
# Age the plain job past HOLD_CLAUSE_2's 1800 s and record whether it is held,
# with the shipped expression and with its first term in parentheses.
condor_ce_qedit $no EnteredCurrentStatus $(( $(date +%s) - 2000 )) >/dev/null
held() { [ "$(condor_ce_q $no -af JobStatus)" = 5 ]; }
# PERIODIC_EXPR_INTERVAL is 5 s; three passes.
wait_for 20 held && echo "SHIPPED_HOLDS=yes" || echo "SHIPPED_HOLDS=no"
cat > /etc/condor-ce/config.d/99-ft-parenthesized-hold.conf <<'EOS'
SYSTEM_PERIODIC_HOLD = (JobStatus != 3) && ($(HOLD_CLAUSE_1) || $(HOLD_CLAUSE_2))
EOS
condor_ce_reconfig >/dev/null
wait_for 60 held && echo "PAREN_HOLDS=yes" || echo "PAREN_HOLDS=no"
echo "PAREN_REASON=$(condor_ce_q $no -af HoldReason)"
rm -f /etc/condor-ce/config.d/99-ft-parenthesized-hold.conf /etc/condor-ce/config.d/99-ft-local-universe.conf; condor_ce_reconfig >/dev/null
condor_ce_rm $no >/dev/null
EOF
)
	expect_eq c start_local_universe 'IriTask =?= true' "$(kv START_LOCAL_UNIVERSE "$out")"
	expect_eq c task_job_completed "12 4 0 alice" "$(kv TASK_JOB "$out")"
	expect_eq c task_job_ran_as_alice_on_ce "alice OUT host=ce.iri.test user=alice" "$(kv TASK_OUT "$out")"
	expect_eq c task_job_never_held 0 "$(kv TASK_HELD "$out")"
	expect_match c plain_local_job_idle '^12 1 (undefined|0)$' "$(kv PLAIN_JOB "$out")"
	expect_eq c plain_local_job_never_started 0 "$(kv PLAIN_STARTED "$out")"
	emit c shipped_system_periodic_hold INFO "SYSTEM_PERIODIC_HOLD from 01-ce-router-defaults.conf parses as a ClassAd: $(kv SPH_PARSES "$out"); holds an idle unrouted local job aged 2000 s: $(kv SHIPPED_HOLDS "$out")"
	emit c parenthesized_system_periodic_hold INFO "SYSTEM_PERIODIC_HOLD with '\$(JobStatus != 3)' written '(JobStatus != 3)': holds that job: $(kv PAREN_HOLDS "$out") ($(kv PAREN_REASON "$out"))"
}

# ---------------------------------------------------------------------------
# d. Route check with condor_ce_job_router_info
# ---------------------------------------------------------------------------

route_check() { # TEST-PREFIX ENV WANT-ROUTE WANT-N SUBMIT-LINES [KEEP_UNDEFINED_OWNER]
	local p=$1 env=$2 want=$3 n=$4 lines=$5 keep=${6:-}
	local out
	out=$({ echo "$CX_PRELUDE"; echo "export KEEP_UNDEFINED_OWNER=$keep"; inc route_match.sh; } | cx "$env" alice "$lines" 2>/dev/null)
	expect_eq d "$p.route" "$want" "$(kv MATCH_ROUTE "$out")"
	expect_eq d "$p.candidates" "$n" "$(kv CANDIDATES "$out")"
}

test_d_condor() {
	route_check condor.vanilla ce-condor Condor_Pool 1 $'universe = vanilla\n+IriJob = true'
	route_check condor.local ce-condor "" 0 $'universe = local\n+IriTask = true'
	route_check condor.owner_undefined ce-condor "" 0 'universe = vanilla' 1
}

test_d_slurm() {
	route_check slurm.no_queue ce-slurm Slurm_debug 1 'universe = vanilla'
	route_check slurm.queue_short ce-slurm Slurm_short 1 $'universe = vanilla\n+queue = "short"'
	route_check slurm.queue_unknown ce-slurm "" 0 $'universe = vanilla\n+queue = "nosuch"'
}

# ---------------------------------------------------------------------------
# e, f and the route change: BLAHP jobs on ce-slurm
# ---------------------------------------------------------------------------

# The jobs every ce-slurm phase submits, NAME|USER|SUBMIT-LINES.
SLURM_JOBS=(
	'e|alice|'
	'f-cores|alice|+xcount = 2\n+maxMemory = 500\n+maxWallTime = 10\n+queue = "short"'
	'f-whole|alice|+WantWholeNode = true\n+BatchRuntime = 300\n+xcount = 4'
	'r-multi|alice|+HostNumber = 2\n+xcount = 4\n+BatchProject = "iri-shared"\nrequest_gpus = 1'
	'r-badproj|bob|+BatchProject = "alice-proj"'
)

# slurm_jobs TAG: submit every SLURM_JOBS entry concurrently, results in $CACHE/TAG-NAME.out
slurm_jobs() {
	local tag=$1 spec name user lines
	local pids=()
	for spec in "${SLURM_JOBS[@]}"; do
		IFS='|' read -r name user lines <<<"$spec"
		run_in ce-slurm "$user" slurm_job.sh "$name" 420 "$(printf '%b' "$lines")" > "$CACHE/$tag-$name.out" &
		pids+=($!)
	done
	wait "${pids[@]}"
}
res() { cat "$CACHE/$1-$2.out"; }
# sbatch_lines TAG NAME: the job's #SBATCH options (not -o/-e), sorted:
# BLAHP's order of them varies between HTCondor versions and Slurm ignores it.
sbatch_lines() { res "$1" "$2" | sed -n 's/^SBATCH=//p' | grep -Ev '^-[oe] ' | LC_ALL=C sort; }
# options OPTION...: the options as sbatch_lines writes them.
options() { printf '%s\n' "$@" | LC_ALL=C sort; }
sacct_line() { kv SACCT "$(res "$1" "$2")"; }

test_e() { # TAG
	local r
	r=$(res "$1" e)
	expect_eq e source_completed "4 0 $(kv ROUTED "$r") 5 alice true" "$(kv SRC_AD "$r")"
	expect_eq e routed_completed "4 0 9 alice true batch slurm" "$(kv ROUTED_AD "$r")"
	expect_match e stdout_delivered_to_initialdir_output '^alice [0-9]+ OUT host=c[12] user=alice ' "$(kv FILE_out "$r")"
	expect_match e stderr_delivered_to_absolute_error '^alice [0-9]+ ERR host=c[12]$' "$(kv FILE_err "$r")"
	local saved
	saved=$(kv SAVED "$r")
	expect_match e wrapper_redirects_to_requested_paths "> \"$(kv DIR "$r")/job.out\" 2> \"$(kv DIR "$r")/job.err\"" \
		"$(root_in ce-slurm "$saved" <<<'grep -F "/job.out" "$1/submit.script"')"
	emit e job_cwd INFO "job cwd: $(kv FILE_out "$r" | sed 's/.*cwd=//'); a file written to a relative path: $(kv REL "$r") after the job (blah_run_in_workdir=no, the default)"
}

test_e_workdir() {
	local r
	root_in ce-slurm <<<'echo blah_run_in_workdir=yes >> /etc/blah.config' >/dev/null
	r=$(run_in ce-slurm alice slurm_job.sh e-workdir 420 '')
	root_in ce-slurm <<<"sed -i '/^blah_run_in_workdir=yes/d' /etc/blah.config" >/dev/null
	emit e job_cwd_run_in_workdir INFO "with blah_run_in_workdir=yes: $(kv FILE_out "$r" | sed 's/.*user=alice //'); relative file: $(kv REL "$r")"
}

test_f() { # TAG
	local t=$1
	expect_eq f cores.sbatch "$(options '-t 10' '--mem=500' '-p short' '-n 2' '-N 1')" "$(sbatch_lines "$t" f-cores)"
	expect_eq f cores.sacct "alice|alice-proj|short|1|2|500M|10|billing=2,cpu=2,mem=500M,node=1|COMPLETED" "$(sacct_line "$t" f-cores)"
	expect_eq f whole.sbatch "$(options '-t 5' '--mem=2000' '-p debug' '-N 1' '-n 4' '--exclusive')" "$(sbatch_lines "$t" f-whole)"
	expect_match f whole.sacct '^alice\|alice-proj\|debug\|1\|4\|2000M\|5\|billing=4,cpu=4,(gres/gpu=2,)?mem=2000M,node=1\|COMPLETED$' "$(sacct_line "$t" f-whole)"
	expect_eq f whole.source_completed "4 0" "$(kv SRC_AD "$(res "$t" f-whole)" | cut -d' ' -f1-2)"
}

# Baseline (packaged router defaults): what the source attributes do today.
test_route_baseline() { # TAG
	local t=$1
	expect_eq route baseline.multi.sbatch "$(options '-A iri-shared' '-t 4320' '--mem=2000' '-p debug' '-n 4' '-N 1' '--gres=gpu:1')" "$(sbatch_lines "$t" r-multi)"
	expect_match route baseline.multi.sacct '^alice\|iri-shared\|debug\|1\|4\|.*gres/gpu=1.*\|COMPLETED$' "$(sacct_line "$t" r-multi)"
	expect_match route baseline.badproj.held 'Invalid account' "$(kv HOLD "$(res "$t" r-badproj)")"
	expect_eq route baseline.badproj.sbatch_A '-A alice-proj' "$(sbatch_lines "$t" r-badproj | grep -- '^-A')"
}

test_route_changed() { # TAG BASELINE-TAG
	local t=$1 b=$2 name
	expect_eq route changed.multi.sbatch "$(options '-A iri-shared' '-t 4320' '--mem=2000' '-p debug' '-n 4' '-N 2' '--gres=gpu:1')" "$(sbatch_lines "$t" r-multi)"
	# --mem and --gres are per node in Slurm: 2 nodes x 2000M, 2 nodes x 1 GPU.
	expect_eq route changed.multi.sacct 'alice|iri-shared|debug|2|4|4000M|4320|billing=4,cpu=4,gres/gpu=2,mem=4000M,node=2|COMPLETED' "$(sacct_line "$t" r-multi)"
	expect_eq route changed.multi.nodelist 'c[1-2]' "$(kv NODES "$(res "$t" r-multi)")"
	# Jobs that do not set HostNumber: the same #SBATCH lines as the baseline.
	for name in e f-cores f-whole r-badproj; do
		expect_eq route "unchanged.$name.sbatch" "$(sbatch_lines "$b" "$name")" "$(sbatch_lines "$t" "$name")"
	done
	expect_eq route unchanged.f-cores.sacct "$(sacct_line "$b" f-cores)" "$(sacct_line "$t" f-cores)"
	# Routed ads for would-be jobs, from the router itself: identical without HostNumber.
	expect_eq route unchanged.routed_ads "$(cat "$CACHE/$b-routed-ads.txt")" "$(routed_ads)"
	expect_match route changed.routed_ad_hostnumber 'HostNumber = 3' "$(routed_ad_with_hosts)"
	emit route source_attributes INFO "HostNumber (new) -> BLAHP -h -> #SBATCH -N; BatchProject -> -A and RequestGPUs (request_gpus) -> --gres=gpu:N already pass through unchanged"
}

# The routed ads (minus per-run values) the router would produce for a set of
# would-be jobs without HostNumber.
routed_ads() {
	root_in ce-slurm <<'EOF'
rm -rf /tmp/ft-routed && mkdir -m 755 /tmp/ft-routed && cd /tmp/ft-routed
i=0
for extra in '' '+xcount = 2
+maxMemory = 500
+maxWallTime = 10
+queue = "short"' '+WantWholeNode = true
+BatchRuntime = 300
+xcount = 4' 'request_gpus = 2
+BatchProject = "p"'; do
	i=$((i + 1))
	printf 'universe = vanilla\nexecutable = /bin/true\n%s\nqueue\n' "$extra" > s$i.sub
	condor_ce_submit -dump a$i.ad s$i.sub >/dev/null 2>&1
	sed -i 's/^Owner=undefined$/Owner="alice"/' a$i.ad
	condor_ce_job_router_info -route-jobs r$i.ad -jobads a$i.ad >/dev/null 2>&1
	grep -Ev '^(EnteredCurrentStatus|QDate|GlobalJobId|RoutedFromJobId|ClusterId|HTCondorCEVersion|Environment) ' r$i.ad | sed "s/^/$i: /"
done
EOF
}
routed_ad_with_hosts() {
	root_in ce-slurm <<'EOF'
rm -rf /tmp/ft-routed && mkdir -m 755 /tmp/ft-routed && cd /tmp/ft-routed
printf 'universe = vanilla\nexecutable = /bin/true\n+HostNumber = 3\n+xcount = 6\nqueue\n' > s.sub
condor_ce_submit -dump a.ad s.sub >/dev/null 2>&1
sed -i 's/^Owner=undefined$/Owner="alice"/' a.ad
condor_ce_job_router_info -route-jobs r.ad -jobads a.ad >/dev/null 2>&1
grep -E '^(HostNumber|NodeNumber) ' r.ad
EOF
}

# ---------------------------------------------------------------------------

phase_condor() {
	env_up ce-condor || { "$ENV_DIAG" iri-ce-condor || true; emit setup ce-condor FAIL "environment did not come up"; return; }
	test_a_condor
	test_b
	test_c
	test_d_condor
	env_down ce-condor
}

phase_slurm() {
	env_up ce-slurm || { "$ENV_DIAG" iri-ce-slurm || true; emit setup ce-slurm FAIL "environment did not come up"; return; }
	slurm_jobs packaged
	test_e packaged
	test_a_slurm "$(kv SRC "$(res packaged e)")" "$(kv ROUTED "$(res packaged e)")"
	test_a_slurm_queue
	test_d_slurm
	test_f packaged
	test_route_baseline packaged
	routed_ads > "$CACHE/packaged-routed-ads.txt"
	test_e_workdir
}

phase_route() {
	[ -s "$CE_ROUTER_DEFAULTS" ] || { emit setup route FAIL "CE_ROUTER_DEFAULTS not found: $CE_ROUTER_DEFAULTS"; return; }
	[ -s "$CACHE/packaged-routed-ads.txt" ] || { emit setup route FAIL "run the slurm phase first (no baseline)"; return; }
	emit route router_defaults INFO "$CE_ROUTER_DEFAULTS (sha256 $(shasum -a 256 "$CE_ROUTER_DEFAULTS" | cut -c1-12))"
	env_up ce-slurm "$CE_ROUTER_DEFAULTS" || { "$ENV_DIAG" iri-ce-slurm || true; emit setup ce-slurm FAIL "environment did not come up"; return; }
	slurm_jobs changed
	test_route_changed changed packaged
	env_down ce-slurm
}

if [ $# -eq 0 ]; then phases=(condor slurm route); else phases=("$@"); fi
expected=0
for p in "${phases[@]}"; do
	case "$p" in
	condor | slurm | route) expected=$((expected + $(expected_checks "$p"))); "phase_$p" ;;
	*) echo "unknown phase $p" >&2; exit 2 ;;
	esac
done
# slurm without route leaves ce-slurm up for a later `run.sh route`.

jq -cn --argjson e "$expected" --argjson r "$FT_CHECKS" --argjson p "$FT_PASS" --argjson f "$FT_FAIL" --argjson i "$FT_INFO" \
	--arg phases "${phases[*]}" '{summary:true, phases:$phases, expected:$e, ran:$r, passed:$p, failed:$f, info:$i}'
[ "$FT_FAIL" -eq 0 ] && [ "$FT_CHECKS" -eq "$expected" ]
