#!/usr/bin/env bash
# Run the pinned AmSC toolkit's own integration test, unmodified, against one
# IRI endpoint.
#
#   run_toolkit_integration.sh BASE_URL TOKEN [EXPECTED_PASSED]
#
# BASE_URL is the server root (the toolkit appends /api/v2/...), e.g.
# http://localhost:18080. EXPECTED_PASSED defaults to 2 (test_discover and
# test_job_lifecycle for our one profile). The run is valid only if pytest
# collected and executed tests; the gate is the passed count, read from
# pytest's own JUnit XML.
#
# The test passes even when the job's stdout is never downloaded, so the
# runner also reads the log (toolkit_evidence.py) and, unless
# IRI_TOOLKIT_REQUIRE_OUTPUT=0, fails when stdout was not retrieved.
#
# Output: $HCACHE/runs/toolkit-*/ (junit.xml, pytest.log, summary.json, evidence.json).
. "$(dirname "$0")/../lib/common.sh"

[ $# -ge 2 ] || die "usage: $0 BASE_URL TOKEN [EXPECTED_PASSED]"
base_url=${1%/}
token=$2
expected=${3:-2}
profile=${IRI_TOOLKIT_PROFILE:-htcondor-iri-harness}

venv=$(ensure_venv clients "$HARNESS_DIR/clients/requirements.lock")
toolkit=$(fetch_src iri-facility-api-toolkit "$IRI_TOOLKIT_REPO" "$IRI_TOOLKIT_COMMIT")
run=$(new_run_dir toolkit)

# The installed amscrot-py must be the code at the pinned toolkit commit.
"$venv/bin/python" -I "$HARNESS_DIR/lib/same_tree.py" \
	"$toolkit/amscrot" "$("$venv/bin/python" -I -c 'import amscrot, os; print(os.path.dirname(amscrot.__file__))')" \
	|| die "installed amscrot-py differs from $IRI_TOOLKIT_COMMIT"

# Every request goes through the recording proxy: the exchanges are the
# evidence that the run reached the server, and the input to test/differential.
start_proxy "$base_url" "$run" "$venv/bin/python"

# The test reads only ~/.amscrot/credentials.yml: give it a HOME of its own.
home="$run/home"
mkdir -p "$home/.amscrot"
umask 077
cat >"$home/.amscrot/credentials.yml" <<EOF
$profile:
  client_type: AMSC_IRI
  api_endpoint: $PROXY_URL
  api_key: $token
EOF
umask 022

# Copy the test file out of the clone so pytest's rootdir, conftest discovery
# and cwd are ours, not the third-party repo's.
mkdir -p "$run/tests"
cp "$toolkit/tests/test_iri_integration.py" "$run/tests/"
cat >"$run/pytest.ini" <<'EOF'
[pytest]
markers =
    integration: integration tests against external services
EOF

set +e
(cd "$run" && HOME="$home" IRI_TEST_PROFILES="$profile" PYTHONDONTWRITEBYTECODE=1 \
	"$venv/bin/python" -I -m pytest -p no:cacheprovider -rA -v -s \
	--junitxml="$run/junit.xml" tests/test_iri_integration.py) >"$run/pytest.log" 2>&1
rc=$?
set -e
stop_proxy
n=$(exchange_count "$run")
log "toolkit run made $n HTTP requests"
[ "$n" -gt 0 ] || die "INVALID: no request reached the server"

log "toolkit run: $run (pytest rc=$rc)"
# The test passes without retrieving output; check that separately.
# IRI_TOOLKIT_REQUIRE_OUTPUT=0 records the evidence without gating on it.
evidence_rc=0
"$venv/bin/python" -I "$HARNESS_DIR/clients/toolkit_evidence.py" "$run/pytest.log" "$run/evidence.json" \
	$([ "${IRI_TOOLKIT_REQUIRE_OUTPUT:-1}" = 1 ] && echo --require-output) || evidence_rc=$?
gate_rc=0
"$venv/bin/python" -I "$HARNESS_DIR/lib/junit_gate.py" "$run/junit.xml" \
	--expect-passed "$expected" --pytest-rc "$rc" --summary "$run/summary.json" --label toolkit || gate_rc=$?
[ "$gate_rc" -ne 0 ] && exit "$gate_rc"
exit "$evidence_rc"
