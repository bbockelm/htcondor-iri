#!/usr/bin/env bash
# Run iri-facility-api-examples' genesis_hackathon scripts 01..10, unmodified,
# against one IRI endpoint, through the recording proxy. See examples_driver.py
# for what is checked and why the generated config takes the "esnet" slot.
#
#   run_examples.sh BASE_URL TOKEN [examples_driver.py options...]
#
# BASE_URL is the server root (the scripts get BASE_URL/api/v2).
# e.g. --job-dir /tmp --account interactive --queue default
# Output: $HCACHE/runs/examples-*/ (outcomes.json, exchanges.jsonl, run.log).
. "$(dirname "$0")/../lib/common.sh"

[ $# -ge 2 ] || die "usage: $0 BASE_URL TOKEN [options]"
base_url=${1%/}
token=$2
shift 2

venv=$(ensure_venv clients "$HARNESS_DIR/clients/requirements.lock")
src=$(fetch_src iri-facility-api-examples "$IRI_EXAMPLES_REPO" "$IRI_EXAMPLES_COMMIT")
run=$(new_run_dir examples)
# A scratch copy: the only file the driver adds is the generated config.
mkdir -p "$run/examples"
git -C "$src" archive HEAD genesis_hackathon iri | tar -x -C "$run/examples"

start_proxy "$base_url" "$run" "$venv/bin/python"
set +e
(cd "$run" && "$venv/bin/python" -I "$HARNESS_DIR/clients/examples_driver.py" --examples "$run/examples" \
	--api-url "$PROXY_URL/api/v2" --token "$token" --out "$run/outcomes.json" "$@") 2>&1 | tee "$run/run.log" >&2
rc=${PIPESTATUS[0]}
set -e
stop_proxy
log "examples run: $run ($(exchange_count "$run") HTTP requests, rc=$rc)"
[ "$(exchange_count "$run")" -gt 0 ] || die "INVALID: no request reached the server"
exit "$rc"
