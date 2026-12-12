#!/usr/bin/env bash
# Call all 48 operations through amsc-iri-v2 (generated_client_all_ops.py),
# through the recording proxy.
#
#   run_generated_client.sh BASE_URL TOKEN [generated_client_all_ops.py options...]
#
# e.g. --fs-dir /tmp --job-dir /tmp --unimplemented test/contract/unimplemented.txt
# Output: $HCACHE/runs/generated-*/ (results.json, exchanges.jsonl, run.log).
. "$(dirname "$0")/../lib/common.sh"

[ $# -ge 2 ] || die "usage: $0 BASE_URL TOKEN [options]"
base_url=${1%/}
token=$2
shift 2

venv=$(ensure_venv clients "$HARNESS_DIR/clients/requirements.lock")
run=$(new_run_dir generated)
start_proxy "$base_url" "$run" "$venv/bin/python"

set +e
(cd "$run" && "$venv/bin/python" -I "$HARNESS_DIR/clients/generated_client_all_ops.py" \
	--base-url "$PROXY_URL" --token "$token" --out "$run/results.json" "$@") 2>&1 | tee "$run/run.log" >&2
rc=${PIPESTATUS[0]}
set -e
stop_proxy
log "generated client run: $run ($(exchange_count "$run") HTTP requests, rc=$rc)"
[ "$(exchange_count "$run")" -gt 0 ] || die "INVALID: no request reached the server"
exit "$rc"
