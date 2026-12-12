#!/usr/bin/env bash
# Run one Docker-based suite the way CI does, and gather what it wrote.
#
#   test/ci/run_suite.sh SUITE
#
# SUITE                 what runs
#   firsttests          test/firsttests/ap/run.sh (env.sh up/down around it)
#   status-account      test/env/ap/status-account-test.sh (env.sh up/down around it)
#   allocation          test/env/ap/allocation-test.sh (env.sh up/down around it)
#   compute             test/integration/compute/run.sh
#   tasks               test/integration/tasks/run.sh
#   offhost             test/offhost/ap/run.sh
#   clients             test/reference/baseline.sh, then test/integration/clients/run.sh
#   ce-firsttests-condor  test/firsttests/ce/run.sh condor
#   ce-firsttests-slurm   test/firsttests/ce/run.sh slurm route
#   ce-compute-slurm      test/integration/ce/run.sh slurm packaged
#   ce-compute-condor     test/integration/ce/run.sh condor
#   offhost-ce-condor     test/offhost/ce/run.sh condor
#   offhost-ce-slurm      test/offhost/ce/run.sh slurm
#   demo                test/demo/run.sh (TestDemo on Linux, as an ordinary user)
#
# The exit status is the suite's own. Its results and logs are copied to
# OUT (default .cache/ci/SUITE), leaving out tokens, keys and binaries.
#
# Environment:
#   HTCONDORDB_REPO   htcondordb checkout the images are built from
#                     (default ~/projects/htcondordb)
#   HTCONDORDB_REF    its ref (default the tag of the version test/deps/go.mod
#                     requires)
set -uo pipefail

suite=${1:?usage: $0 SUITE}
root=$(cd "$(dirname "$0")/../.." && pwd)
out=${OUT:-$root/.cache/ci/$suite}
export HTCONDORDB_REPO=${HTCONDORDB_REPO:-$HOME/projects/htcondordb}
export HTCONDORDB_SRC=$HTCONDORDB_REPO
apenv=$root/test/env/ap/env.sh
rm -rf "$out"
mkdir -p "$out"

log() { printf '[ci] %s\n' "$*" >&2; }

# gather SRC...: copy each result directory into $out, without credentials
# and binaries. Recorded requests can carry bearer tokens: every JWT left in
# the copy is replaced by <redacted-jwt>.
gather() {
	local src
	for src in "$@"; do
		[[ -e $src ]] || { log "no $src"; continue; }
		rsync -a --exclude tokens --exclude certs --exclude slot --exclude bin \
			--exclude build --exclude firsttests --exclude home --exclude '*.key' --exclude '*.jwt' \
			--exclude reference.env --exclude 'uv-*' --exclude venv --exclude bootstrap --exclude src \
			"$src" "$out/"
	done
	grep -rlE 'eyJ[A-Za-z0-9_-]{8,}\.' "$out" 2>/dev/null | while IFS= read -r f; do
		perl -pi -e 's/eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*/<redacted-jwt>/g' "$f"
	done
}

# ap_logs CONTAINER: the AP's HTCondor logs, before it is torn down.
ap_logs() {
	mkdir -p "$out/condor-logs"
	docker exec "$1" tar -C /var/log/condor -cf - . 2>/dev/null | tar -xf - -C "$out/condor-logs" 2>/dev/null || true
}

rc=0
case $suite in
firsttests)
	"$apenv" up || rc=$?
	if ((rc == 0)); then
		"$root/test/firsttests/ap/run.sh" || rc=$?
	fi
	ap_logs "${IRI_AP_CONTAINER:-iri-ap-ap}"
	"$apenv" down >/dev/null 2>&1 || true
	gather "$root/.cache/firsttests/ap"
	;;
status-account)
	"$apenv" up || rc=$?
	if ((rc == 0)); then
		"$root/test/env/ap/status-account-test.sh" 2>&1 | tee "$out/status-account.txt"
		rc=${PIPESTATUS[0]}
	fi
	ap_logs "${IRI_AP_CONTAINER:-iri-ap-ap}"
	"$apenv" down >/dev/null 2>&1 || true
	;;
allocation)
	"$apenv" up || rc=$?
	if ((rc == 0)); then
		"$root/test/env/ap/allocation-test.sh" 2>&1 | tee "$out/allocation.txt"
		rc=${PIPESTATUS[0]}
	fi
	ap_logs "${IRI_AP_CONTAINER:-iri-ap-ap}"
	"$apenv" down >/dev/null 2>&1 || true
	;;
compute)
	"$root/test/integration/compute/run.sh" || rc=$?
	gather "$root/.cache/integration/compute"
	;;
tasks)
	"$root/test/integration/tasks/run.sh" || rc=$?
	gather "$root/.cache/integration/tasks"
	;;
offhost)
	"$root/test/offhost/ap/run.sh" || rc=$?
	gather "$root/.cache/offhost/ap"
	;;
clients)
	"$root/test/reference/baseline.sh" || rc=$?
	if ((rc == 0)); then
		"$root/test/integration/clients/run.sh" || rc=$?
	fi
	gather "$root/.cache/integration/clients" "$root/.cache/harness/baseline-reference"
	;;
ce-firsttests-condor | ce-firsttests-slurm | ce-compute-slurm | ce-compute-condor)
	"$root/test/env/ce-common/prepare.sh" || exit 1
	case $suite in
	ce-firsttests-condor) cmd=("$root/test/firsttests/ce/run.sh" condor) ;;
	ce-firsttests-slurm) cmd=("$root/test/firsttests/ce/run.sh" slurm route) ;;
	ce-compute-slurm) cmd=("$root/test/integration/ce/run.sh" slurm packaged) ;;
	ce-compute-condor) cmd=("$root/test/integration/ce/run.sh" condor) ;;
	esac
	# One JSON object per check on stdout, then the summary line.
	"${cmd[@]}" | tee "$out/results.jsonl"
	rc=${PIPESTATUS[0]}
	;;
offhost-ce-condor | offhost-ce-slurm)
	"$root/test/env/ce-common/prepare.sh" || exit 1
	ce=${suite#offhost-ce-}
	"$root/test/offhost/ce/run.sh" "$ce" || rc=$?
	gather "$root/.cache/offhost/ce-$ce"
	;;
demo)
	OUT=$out "$root/test/demo/run.sh" || rc=$?
	;;
*)
	echo "unknown suite $suite" >&2
	exit 2
	;;
esac
gather
log "$suite: exit $rc; results in $out"
exit "$rc"
