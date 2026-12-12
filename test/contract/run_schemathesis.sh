#!/usr/bin/env bash
# Schemathesis against the official v2 schema, positive and negative data,
# including the stateful phase, through the recording proxy. The gate is
# zero 5xx responses.
#
#   run_schemathesis.sh BASE_URL TOKEN [MAX_EXAMPLES]
#
# MAX_EXAMPLES per operation, default 25. IRI_SCHEMATHESIS_SEED fixes the seed.
# IRI_UNIMPLEMENTED (file or a,b,c): operationIds whose 501s are by design.
# Gate (schemathesis_gate.py): every official operation was exercised, at
# least one request was recorded, and no response was 5xx.
# Output: $HCACHE/runs/schemathesis-*/ (junit-{free,seeded}.xml, events-*.ndjson, exchanges.jsonl, gate.json).
. "$(dirname "$0")/../lib/common.sh"

[ $# -ge 2 ] || die "usage: $0 BASE_URL TOKEN [MAX_EXAMPLES]"
base_url=${1%/}
token=$2
max_examples=${3:-25}

venv=$(ensure_venv validator "$HARNESS_DIR/contract/requirements.lock")
docs=$(fetch_src iri-facility-api-docs "$IRI_DOCS_REPO" "$IRI_DOCS_COMMIT")
schema="$docs/specification-v2/openapi/all_spec_v2.yaml"
run=$(new_run_dir schemathesis)

start_proxy "$base_url" "$run" "$venv/bin/python"
# Pass "free": random path ids. Pass "seeded": path resource ids pinned to real
# resources, so fuzzed bodies reach the handlers instead of stopping at 404.
"$venv/bin/python" -I "$HARNESS_DIR/contract/schemathesis_config.py" "$base_url" "$token" "$run/seeded.toml" >&2
: >"$run/empty.toml"
rc=0
for pass in free seeded; do
	cfg="$run/empty.toml"
	[ "$pass" = seeded ] && cfg="$run/seeded.toml"
	set +e
	(cd "$run" && "$venv/bin/schemathesis" --config-file "$cfg" run "$schema" --url "$PROXY_URL" \
		--header "Authorization: Bearer $token" \
		--mode all --phases examples,coverage,fuzzing,stateful \
		--checks not_a_server_error --continue-on-failure \
		--max-examples "$max_examples" ${IRI_SCHEMATHESIS_SEED:+--seed "$IRI_SCHEMATHESIS_SEED"} \
		--generation-database none --workers 1 --no-color \
		--report junit,ndjson --report-junit-path "$run/junit-$pass.xml" --report-ndjson-path "$run/events-$pass.ndjson") \
		>"$run/schemathesis-$pass.log" 2>&1
	prc=$?
	set -e
	log "schemathesis pass $pass: rc=$prc"
	[ "$prc" -eq 0 ] || rc=$prc
done
stop_proxy
log "schemathesis run: $run (rc=$rc, $(exchange_count "$run") HTTP requests)"
exec "$venv/bin/python" -I "$HARNESS_DIR/contract/schemathesis_gate.py" --junit "$run/junit-free.xml" --junit "$run/junit-seeded.xml" \
	--official-schema "$schema" --exchanges "$run/exchanges.jsonl" --unimplemented "${IRI_UNIMPLEMENTED:-}" \
	--schemathesis-rc "$rc" --summary "$run/gate.json"
