#!/bin/bash
# Filesystem tasks end to end on the `ap` environment (test/env/ap):
# htcondor-iri serve co-located on the AP (run as root, like the slot
# under condor_master), an OIDC test issuer beside it, and
# tasks_test.go driving the HTTP API from the host as alice and bob.
#
#   test/integration/tasks/run.sh [go test flags...]
#
# The environment runs under its own compose project, container name and
# network (COMPOSE_PROJECT_NAME, IRI_TASKS_CONTAINER, IRI_TASKS_NETWORK), so
# it can run beside another copy. It uses the iri-ap:dev image, building it
# with test/env/ap/env.sh only when it is missing. KEEP=1 leaves it up;
# GENERATED=1 also runs test/clients/run_generated_client.sh against it.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../../.." && pwd)
envdir=$repo/test/env/ap
work=$repo/.cache/integration/tasks
slot=$work/slot

export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-iri-tasks}
export IRI_TASKS_CONTAINER=${IRI_TASKS_CONTAINER:-iri-tasks-ap}
export IRI_TASKS_NETWORK=${IRI_TASKS_NETWORK:-iri-tasks}
export IRI_SLOT_DIR=$slot
export FIRSTTESTS_BIN_DIR=$work/firsttests
ctr=$IRI_TASKS_CONTAINER

compose() { docker compose -f "$envdir/compose.yaml" -f "$here/compose.override.yaml" "$@"; }
log() { printf '[tasks-it] %s\n' "$*" >&2; }

cleanup() {
	if [[ "${KEEP:-0}" == 1 ]]; then
		log "KEEP=1: $ctr left running (compose project $COMPOSE_PROJECT_NAME)"
		return
	fi
	docker exec "$ctr" cat /var/log/condor/IriLog >"$work/IriLog" 2>/dev/null || true
	compose down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT

# A container left by KEEP=1 still has the old slot directory mounted.
compose down -v --remove-orphans >/dev/null 2>&1 || true

# The slot: binaries, knobs, mapfile.
rm -rf "$slot"
mkdir -p "$slot/config.d" "$slot/etc" "$FIRSTTESTS_BIN_DIR"
case "$(docker info --format '{{.Architecture}}')" in
aarch64 | arm64) goarch=arm64 ;;
x86_64 | amd64) goarch=amd64 ;;
*) log "unknown docker architecture"; exit 1 ;;
esac
(cd "$repo" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -trimpath -o "$slot/" ./cmd/htcondor-iri ./cmd/iri-test-issuer)
chmod 0755 "$slot" "$slot/htcondor-iri" "$slot/iri-test-issuer"
cat >"$slot/config.d/tasks.conf" <<'EOF'
IRI_FACILITY_NAME = IRI test AP
IRI_FACILITY_SHORT_NAME = iriap
IRI_LISTEN = 0.0.0.0:8443
# Plain HTTP: the tests do not use the AP's HTCondor host certificate.
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
# run.sh sends standard error to the log file itself.
IRI_LOG =
IRI_FILESYSTEMS = home
IRI_FILESYSTEM_home_ROOT = /home
IRI_FILESYSTEM_home_LOGICAL_NAME = home
IRI_AUTH_PROVIDERS = test
IRI_AUTH_test_TYPE = oidc
IRI_AUTH_test_ISSUER = http://127.0.0.1:8900
IRI_AUTH_test_AUDIENCE = https://iri.test
IRI_AUTH_test_MAPFILE = /etc/htcondor-iri/test.map
# Short, so the test sees a read task leave the queue.
IRI_TASK_LINGER = 10
EOF
cat >"$slot/etc/test.map" <<'EOF'
SCITOKENS /^http:\/\/127\.0\.0\.1:8900,(alice|bob)$/ \1
EOF

if ! docker image inspect "${IRI_AP_IMAGE:-iri-ap:dev}" >/dev/null 2>&1; then
	log "building iri-ap:dev"
	"$envdir/env.sh" build
fi
log "starting $ctr"
compose up -d --no-build ap

deadline=$((SECONDS + 180))
until docker exec "$ctr" bash -c '
	test -s /etc/condor/passwords.d/POOL &&
	[[ -n "$(condor_status -schedd -af Name 2>/dev/null)" ]] &&
	[[ -n "$(condor_status -any -const "MyType == \"HTCondorDB\"" -af Name 2>/dev/null)" ]]' >/dev/null 2>&1; do
	((SECONDS < deadline)) || { log "AP not ready"; exit 1; }
	sleep 2
done
log "AP ready"

docker exec -d "$ctr" bash -c 'exec /opt/htcondor-iri/iri-test-issuer serve -listen 0.0.0.0:8900 -issuer-url http://127.0.0.1:8900 -keys /var/lib/iri-test-issuer.json >/var/log/condor/IssuerLog 2>&1'
docker exec -d "$ctr" bash -c 'exec /usr/sbin/htcondor-iri serve >>/var/log/condor/IriLog 2>&1'

port() { docker port "$ctr" "$1" | head -1 | sed 's/.*://'; }
base="http://127.0.0.1:$(port 8443)"
issuer="http://127.0.0.1:$(port 8900)"
deadline=$((SECONDS + 60))
until curl -fsS "$base/api/v2/openapi.json" >/dev/null 2>&1 && curl -fsS "$issuer/.well-known/openid-configuration" >/dev/null 2>&1; do
	((SECONDS < deadline)) || { log "server or issuer not up"; docker exec "$ctr" tail -30 /var/log/condor/IriLog >&2 || true; exit 1; }
	sleep 0.5
done
log "server $base, issuer $issuer"

export IRI_BASE_URL=$base IRI_ISSUER_URL=$issuer IRI_CONTAINER=$ctr IRI_RESULTS=$work/latency.json
rc=0
(cd "$repo" && go test -tags iriintegration -count=1 -timeout 20m -v ./test/integration/tasks/ "$@") 2>&1 | tee "$work/go-test.log" || rc=${PIPESTATUS[0]}

if [[ "${GENERATED:-0}" == 1 ]]; then
	token=$(curl -fsS -X POST -H 'Content-Type: application/json' \
		-d '{"sub":"alice","aud":["https://iri.test"],"lifetime_seconds":3600}' "$issuer/test/mint")
	grc=0
	"$repo/test/clients/run_generated_client.sh" "$base" "$token" --fs-dir /home/alice \
		--unimplemented "$repo/test/contract/unimplemented.txt" ${GENERATED_ALLOW:+--allow-not-ok "$GENERATED_ALLOW"} || grc=$?
	log "generated client exit $grc"
	((rc != 0)) || rc=$grc
fi
exit "$rc"
