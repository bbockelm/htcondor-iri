#!/usr/bin/env bash
# Run IRI's validator (verification/site-validation.py at IRI_DOCS_COMMIT)
# against one server, then gate on the files it writes (it exits 0 whatever
# it finds).
#
#   run_validator.sh BASE_URL TOKEN [UNIMPLEMENTED]
#
# BASE_URL is the server root: the validator reads BASE_URL/openapi.json and
# calls the official schema's absolute /api/v2/... paths on it.
# UNIMPLEMENTED is a file with one operationId per line (# comments allowed),
# or a comma-separated list; default none. The gate (validator_gate.py):
#   - spec compliance: missing operationIds == UNIMPLEMENTED, exactly;
#   - official-schema run: positive test count, zero failures/errors;
#   - no 5xx response anywhere in the run (from the recording proxy).
# Output: $HCACHE/runs/validator-*/ (verification/output/<host>/*, exchanges.jsonl, gate.json).
. "$(dirname "$0")/../lib/common.sh"

[ $# -ge 2 ] || die "usage: $0 BASE_URL TOKEN [UNIMPLEMENTED]"
base_url=${1%/}
token=$2
unimplemented=${3:-}

venv=$(ensure_venv validator "$HARNESS_DIR/contract/requirements.lock")
docs=$(fetch_src iri-facility-api-docs "$IRI_DOCS_REPO" "$IRI_DOCS_COMMIT")
run=$(new_run_dir validator)
# site-validation.py writes to <its own dir>/output: run a copy of the scripts.
mkdir -p "$run/verification"
cp "$docs/verification/site-validation.py" "$docs/verification/api-validator.py" "$run/verification/"
schema="$docs/specification-v2/openapi/all_spec_v2.yaml"

start_proxy "$base_url" "$run" "$venv/bin/python"
set +e
(cd "$run" && IRI_API_TOKEN="$token" "$venv/bin/python" -I "$run/verification/site-validation.py" \
	--official-schema "$schema" --sites "$PROXY_URL") >"$run/validator.log" 2>&1
rc=$?
set -e
stop_proxy
host=$(printf '%s' "$PROXY_URL" | sed -E 's#^https?://##; s#/.*##; s#:#_#')
log "validator run: $run (site-validation rc=$rc, $(exchange_count "$run") HTTP requests)"

exec "$venv/bin/python" -I "$HARNESS_DIR/contract/validator_gate.py" \
	--out-dir "$run/verification/output/$host" --official-schema "$schema" \
	--exchanges "$run/exchanges.jsonl" --unimplemented "$unimplemented" --summary "$run/gate.json"
