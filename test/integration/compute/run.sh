#!/bin/bash
# Compute integration test: the real htcondor-iri server, co-located on the
# `ap` environment, driven over HTTP.
#
#   test/integration/compute/run.sh        set up, run, tear down (KEEP=1 keeps it up)
#   test/integration/compute/run.sh down   tear down
#
# Runs its own copy of test/env/ap (compose project iri-compute-ap,
# containers iri-compute-ap-ap and iri-compute-ap-remote, network
# iri-compute-ap; COMPOSE_PROJECT_NAME, IRI_COMPUTE_CONTAINER,
# IRI_COMPUTE_REMOTE_CONTAINER and IRI_COMPUTE_NETWORK name others). In the AP container, as root (it mints IDTOKENs with
# the pool signing key), `htcondor-iri serve` listens on :8443 and accepts
# bearer tokens from iri-test-issuer on 127.0.0.1:8900, mapped to alice and
# bob; identities the mapfile does not map go to the mapping service of
# docs/operating/authentication.md, run unchanged but for its paths and
# issuer on localhost:8444. iri-compute-driver then submits, polls,
# updates and cancels jobs and checks the schedd's side. The server's port
# is also published on an ephemeral loopback port (printed) for host-side
# clients.
#
# Results, one JSON object per line: .cache/integration/compute/results.jsonl.
# Exits non-zero unless the driver passed every check.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
envdir="$root/test/env/ap"
out="$root/.cache/integration/compute"
export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-iri-compute-ap}
export COMPUTE_DIR="$out/build"
export IRI_SLOT_DIR="$out/slot"
export FIRSTTESTS_BIN_DIR="$out/firsttests"
export IRI_ENABLE=false
export IRI_COMPUTE_CONTAINER=${IRI_COMPUTE_CONTAINER:-iri-compute-ap-ap}
AP=$IRI_COMPUTE_CONTAINER
AUD=https://iri.test
ISS=http://127.0.0.1:8900
KISS=http://127.0.0.1:8901  # the Keycard issuer

compose() { docker compose -f "$envdir/compose.yaml" -f "$here/compose.compute.yaml" "$@"; }

if [[ "${1:-}" == "down" ]]; then
    compose down -v --remove-orphans
    exit 0
fi

mkdir -p "$out" "$COMPUTE_DIR" "$IRI_SLOT_DIR/config.d" "$IRI_SLOT_DIR/etc" "$FIRSTTESTS_BIN_DIR"
: > "$out/results.jsonl"

# Poll a command until it succeeds or the deadline passes.
poll() { # seconds description command...
    local secs=$1 what=$2; shift 2
    local deadline=$((SECONDS + secs))
    until "$@" >/dev/null 2>&1; do
        if (( SECONDS >= deadline )); then
            echo "timed out after ${secs}s: $what" >&2
            return 1
        fi
        sleep 1
    done
}

goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}  # the Docker host's, as GOARCH
echo "== building htcondor-iri, iri-test-issuer and iri-compute-driver (linux/$goarch)"
export PATH="$HOME/sdk/go1.26.8/bin:$PATH"
build() { (cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$1" "$2"); }
build "$IRI_SLOT_DIR/htcondor-iri" ./cmd/htcondor-iri
build "$COMPUTE_DIR/iri-test-issuer" ./cmd/iri-test-issuer
build "$COMPUTE_DIR/iri-compute-driver" ./test/integration/compute/driver
cp "$here/iri.conf" "$IRI_SLOT_DIR/config.d/compute.conf"
cp "$here/test.map" "$IRI_SLOT_DIR/etc/test.map"
# The example mapping service from the docs, mapping its one CILogon
# subject, as issued by either test issuer, to alice.
awk '/^```python/{f=1;next} f&&/^```/{f=0} f' "$root/docs/operating/authentication.md" |
    sed -e 's#/etc/idmap/#/etc/iri-mapping/#g' -e "/^USERS = /s#\"https://cilogon.org\"#\"$ISS\"#" |
    awk -v k="$KISS" '{print} /^USERS = /{printf "USERS[(\"%s\", \"http://cilogon.org/serverA/users/1234\")] = \"alice\"\n", k}' \
    > "$COMPUTE_DIR/mapping-service.py"
grep -q "^USERS = {(\"$ISS\"," "$COMPUTE_DIR/mapping-service.py" &&
    grep -q "^USERS\[(\"$KISS\"," "$COMPUTE_DIR/mapping-service.py" ||
    { echo "mapping service example not found in the docs" >&2; exit 1; }

if ! docker image inspect "${IRI_AP_IMAGE:-iri-ap:dev}" >/dev/null 2>&1; then
    "$envdir/env.sh" build
fi

echo "== starting $AP"
compose up -d --no-build ap
poll 180 "AP ready" docker exec $AP bash -c '
    test -s /etc/condor/passwords.d/POOL &&
    [[ -n "$(condor_status -schedd -af Name)" && -n "$(condor_status -af Name)" ]] &&
    [[ -n "$(condor_status -any -const "MyType == \"HTCondorDB\"" -af Name)" ]]'
docker exec -u 0 $AP bash -ec '
install -d -o alice -g alice -m 0755 /home/alice/iri-compute /home/alice/iri-compute/café
install -d -m 0700 /var/lib/htcondor-iri /root/iri-tokens'

echo "== iri-test-issuer and htcondor-iri serve (AP, as root)"
docker exec -u 0 $AP pkill -x iri-test-issuer || true
docker exec -u 0 $AP pkill -x htcondor-iri || true
docker exec -d -u 0 $AP bash -c "exec /opt/compute/iri-test-issuer serve -listen 127.0.0.1:8900 -alg ES256 \
    -keys /root/iri-tokens/keys.json > /tmp/iri-issuer.log 2>&1"
docker exec -d -u 0 $AP bash -c "exec /opt/compute/iri-test-issuer serve -listen 127.0.0.1:8901 -alg ES256 \
    -keys /root/iri-tokens/keycard-keys.json > /tmp/iri-keycard-issuer.log 2>&1"
poll 30 "issuer" docker exec $AP curl -sf $ISS/.well-known/openid-configuration
poll 30 "Keycard issuer" docker exec $AP curl -sf $KISS/.well-known/openid-configuration
for u in alice bob; do
    docker exec -u 0 $AP bash -c "umask 077; /opt/compute/iri-test-issuer mint -keys /root/iri-tokens/keys.json \
        -iss $ISS -aud $AUD -sub $u -ttl 2h > /root/iri-tokens/$u"
done
docker exec -u 0 $AP bash -c "umask 077; /opt/compute/iri-test-issuer mint -keys /root/iri-tokens/keys.json \
    -iss $ISS -aud $AUD -sub http://cilogon.org/serverA/users/1234 -ttl 2h > /root/iri-tokens/callout
    /opt/compute/iri-test-issuer mint -keys /root/iri-tokens/keys.json \
    -iss $ISS -aud $AUD -sub unmapped-anywhere -ttl 2h > /root/iri-tokens/unmapped
    /opt/compute/iri-test-issuer mint -keys /root/iri-tokens/keycard-keys.json \
    -iss $KISS -aud $AUD -sub http://cilogon.org/serverA/users/1234 -project physics-lab -ttl 2h > /root/iri-tokens/keycard
    /opt/compute/iri-test-issuer mint -keys /root/iri-tokens/keycard-keys.json \
    -iss $KISS -aud $AUD -sub unmapped-anywhere -project physics-lab -ttl 2h > /root/iri-tokens/keycard-unmapped"

echo "== mapping service (AP, localhost:8444)"
docker exec -u 0 $AP pkill -f mapping-service.py || true
docker exec -u 0 $AP bash -ec '
rm -rf /etc/iri-mapping; install -d -m 0755 /etc/iri-mapping; cd /etc/iri-mapping
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout key.pem -out cert.pem \
    -days 1 -subj /CN=localhost -addext subjectAltName=DNS:localhost 2>/dev/null
(umask 077; head -c 32 /dev/urandom | base64 -w0 > credential)
install -o htcondor-iri -g htcondor-iri -m 0600 credential client.token'
docker exec -d -u 0 $AP bash -c 'exec python3 /opt/compute/mapping-service.py > /tmp/mapping-service.log 2>&1'
poll 30 "mapping service" docker exec $AP curl -s -o /dev/null --cacert /etc/iri-mapping/cert.pem -d '{}' https://localhost:8444/map

docker exec -d -u 0 $AP bash -c 'exec /usr/sbin/htcondor-iri serve > /var/log/condor/IriLog 2>&1'
poll 30 "htcondor-iri listening" docker exec $AP curl -sf http://127.0.0.1:8443/api/v2/facility
port=$(docker port $AP 8443/tcp | head -1 | sed 's/.*://')
echo "server on the host: http://127.0.0.1:$port"
echo "$port" > "$out/port"

echo "== iri-compute-driver"
set +e
docker exec -u 0 $AP /opt/compute/iri-compute-driver -alice-token /root/iri-tokens/alice -bob-token /root/iri-tokens/bob \
    -callout-token /root/iri-tokens/callout -unmapped-token /root/iri-tokens/unmapped \
    -keycard-token /root/iri-tokens/keycard -keycard-unmapped-token /root/iri-tokens/keycard-unmapped \
    > "$out/driver.out" 2> "$out/driver.log"
rc=$?
set -e
grep '^RESULT ' "$out/driver.out" | sed 's/^RESULT //' | tee -a "$out/results.jsonl" || true
grep '^SUMMARY' "$out/driver.out" || true
docker exec $AP cat /var/log/condor/IriLog > "$out/serve.log" || true
docker exec $AP cat /tmp/mapping-service.log > "$out/mapping-service.log" || true
n=$(wc -l < "$out/results.jsonl")
if (( n == 0 )); then
    echo "INVALID: the driver reported no results" >&2
    rc=1
fi
echo "== $n results; driver exit $rc; results in $out/results.jsonl"
if [[ "${KEEP:-0}" != 1 ]]; then
    compose down -v --remove-orphans >/dev/null 2>&1 || true
fi
exit $rc
