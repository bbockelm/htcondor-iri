#!/usr/bin/env bash
# Run every client and contract runner against one IRI endpoint.
#
#   run_all.sh BASE_URL TOKEN OUT_DIR
#
# Runners (each gates itself; see its header): toolkit, generated, examples,
# validator, schemathesis. A failing runner does not stop the others.
# Per-runner options come from the environment:
#   IRI_UNIMPLEMENTED       validator, schemathesis, generated: operationIds the server answers
#                           501 for by design (file or a,b,c; for htcondor-iri,
#                           test/contract/unimplemented.txt)
#   IRI_GENERATED_ARGS      generated_client_all_ops.py options (e.g. "--fs-dir /tmp --job-dir /tmp")
#   IRI_EXAMPLES_ARGS       examples_driver.py options
#   IRI_TOOLKIT_REQUIRE_OUTPUT=0  record, do not gate, the toolkit's stdout retrieval
#   IRI_SCHEMATHESIS_MAX_EXAMPLES (default 25)
#   IRI_RUNNERS             subset, e.g. "toolkit generated"
# OUT_DIR/<runner>/ holds each run; OUT_DIR/summary.json the exit codes
# (0 passed, 1 failed, 2 invalid).
. "$(dirname "$0")/lib/common.sh"

[ $# -eq 3 ] || die "usage: $0 BASE_URL TOKEN OUT_DIR"
base_url=${1%/}
token=$2
out=$3
mkdir -p "$out"
out=$(cd "$out" && pwd)
runners=${IRI_RUNNERS:-toolkit generated examples validator schemathesis}

declare_rc() { printf '%s %s\n' "$1" "$2" >>"$out/rc.txt"; }
verdict_name() {
	case $1 in
	0) echo PASSED ;;
	1) echo FAILED ;;
	2) echo INVALID ;;
	*) echo "ERROR rc=$1" ;;
	esac
}
: >"$out/rc.txt"
for r in $runners; do
	log "=== $r ==="
	set +e
	case $r in
	toolkit) IRI_HARNESS_RUN_DIR="$out/$r" "$HARNESS_DIR/clients/run_toolkit_integration.sh" "$base_url" "$token" ;;
	# shellcheck disable=SC2086
	generated) IRI_HARNESS_RUN_DIR="$out/$r" "$HARNESS_DIR/clients/run_generated_client.sh" "$base_url" "$token" \
		${IRI_UNIMPLEMENTED:+--unimplemented "$IRI_UNIMPLEMENTED"} ${IRI_GENERATED_ARGS:-} ;;
	# shellcheck disable=SC2086
	examples) IRI_HARNESS_RUN_DIR="$out/$r" "$HARNESS_DIR/clients/run_examples.sh" "$base_url" "$token" ${IRI_EXAMPLES_ARGS:-} ;;
	validator) IRI_HARNESS_RUN_DIR="$out/$r" "$HARNESS_DIR/contract/run_validator.sh" "$base_url" "$token" "${IRI_UNIMPLEMENTED:-}" ;;
	schemathesis) IRI_HARNESS_RUN_DIR="$out/$r" "$HARNESS_DIR/contract/run_schemathesis.sh" "$base_url" "$token" "${IRI_SCHEMATHESIS_MAX_EXAMPLES:-25}" ;;
	*) die "unknown runner $r" ;;
	esac >"$out/$r.log" 2>&1
	rc=$?
	set -e
	declare_rc "$r" "$rc"
	log "$r: $(verdict_name "$rc") (log: $out/$r.log)"
done

python3 -I - "$out" <<'PY'
import json, sys
out = sys.argv[1]
rcs = dict(line.split() for line in open(f"{out}/rc.txt"))
names = {"0": "PASSED", "1": "FAILED", "2": "INVALID"}
summary = {r: {"rc": int(c), "verdict": names.get(c, "ERROR")} for r, c in rcs.items()}
json.dump(summary, open(f"{out}/summary.json", "w"), indent=2)
for r, v in summary.items():
    print(f"{r:13} {v['verdict']}")
PY
! grep -qv ' 0$' "$out/rc.txt"
