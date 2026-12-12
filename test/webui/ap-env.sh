#!/bin/bash
# The web interface's browser tests on the AP test environment
# (test/env/ap): htcondor-iri serve with the web interface, co-located on
# the AP and reading its real htcondordb, and iri-test-issuer beside it for
# both browser login and API tokens. alice and bob submit jobs and tasks
# through the IRI API; then Playwright runs e2e/admin.spec.ts (the service
# mode, incidents, events and resource status, against htcondordb's
# tables), e2e/webui.spec.ts (login,
# logout, admin, docs, API reference; not the tests tagged @fixture, which
# need fixture.json), e2e/live.spec.ts (activity from htcondordb) and
# e2e/tryit.spec.ts (every API operation's try-it-out defaults, as alice)
# and e2e/files.spec.ts (submit with inputs, the file browser, live updates
# across a server restart).
#
#   test/webui/ap-env.sh        set up, run, tear down (KEEP=1 keeps it up)
#
# Its own compose project (iri-webui), container and network; the web
# server and issuer on free loopback ports. Needs the iri-ap:dev image
# (built with test/env/ap/env.sh build when missing), the web pages (make
# web), Node.js and Chromium for Playwright. Screenshots go to
# .cache/webui-screenshots/ap/.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
envdir=$repo/test/env/ap
work=$repo/.cache/webui-ap

export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-iri-webui}
export WEBUI_AP_CONTAINER=${WEBUI_AP_CONTAINER:-iri-webui-ap}
export WEBUI_NETWORK=${WEBUI_NETWORK:-iri-webui}
export IRI_SLOT_DIR=$work/slot
export FIRSTTESTS_BIN_DIR=$work/firsttests
ctr=$WEBUI_AP_CONTAINER

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }
export WEBUI_WEB_PORT=${WEBUI_WEB_PORT:-$(free_port)}
export WEBUI_ISSUER_PORT=${WEBUI_ISSUER_PORT:-$(free_port)}
base=http://localhost:$WEBUI_WEB_PORT
iss=http://localhost:$WEBUI_ISSUER_PORT
aud=https://iri.test

compose() { docker compose -f "$envdir/compose.yaml" -f "$here/compose.webui.yaml" "$@"; }
log() { printf '[webui-ap] %s\n' "$*" >&2; }

cleanup() {
    docker exec "$ctr" cat /var/log/condor/IriLog >"$work/IriLog" 2>/dev/null || true
    if [[ "${KEEP:-0}" == 1 ]]; then
        log "KEEP=1: $ctr left running at $base (compose project $COMPOSE_PROJECT_NAME)"
        return
    fi
    compose down -v --remove-orphans >/dev/null 2>&1 || true
}
trap cleanup EXIT

test -f "$repo/webui/dist/index.html" || { log "webui/dist has no pages: run make web"; exit 1; }
compose down -v --remove-orphans >/dev/null 2>&1 || true

# The slot: binaries, knobs, mapfile, client secret.
mkdir -p "$work"
rm -rf "$work/slot"
mkdir -p "$IRI_SLOT_DIR/config.d" "$IRI_SLOT_DIR/etc" "$FIRSTTESTS_BIN_DIR"
case "$(docker info --format '{{.Architecture}}')" in
aarch64 | arm64) goarch=arm64 ;;
x86_64 | amd64) goarch=amd64 ;;
*) log "unknown docker architecture"; exit 1 ;;
esac
(cd "$repo" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -trimpath -tags embed_web -o "$IRI_SLOT_DIR/" ./cmd/htcondor-iri &&
    GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -trimpath -o "$IRI_SLOT_DIR/" ./cmd/iri-test-issuer)
chmod 0755 "$IRI_SLOT_DIR" "$IRI_SLOT_DIR/htcondor-iri" "$IRI_SLOT_DIR/iri-test-issuer"
printf 'web-secret\n' >"$IRI_SLOT_DIR/etc/web-client-secret"
cat >"$IRI_SLOT_DIR/config.d/webui.conf" <<EOF
IRI_FACILITY_NAME = Web Test Facility
IRI_FACILITY_SHORT_NAME = webtest
IRI_LISTEN = 0.0.0.0:$WEBUI_WEB_PORT
# Plain HTTP: the test does not use the host's HTCondor certificate.
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
# The script sends standard error to the log file itself.
IRI_LOG =
IRI_PUBLIC_URL = $base
IRI_COMPUTE_RESOURCES = pool
IRI_FILESYSTEMS = home
IRI_FILESYSTEM_home_ROOT = /home
IRI_STATUS_STORE = memory
# Co-located, the server runs as condor: its state under condor's directory.
IRI_STATE_DIR = /var/lib/condor/iri-state
# Short, so finished tasks reach history while the tests run.
IRI_TASK_LINGER = 10
IRI_AUTH_PROVIDERS = stub
IRI_AUTH_stub_TYPE = oidc
IRI_AUTH_stub_ISSUER = $iss
IRI_AUTH_stub_AUDIENCE = $aud
IRI_AUTH_stub_MAPFILE = /etc/htcondor-iri/users.map
IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = stub
IRI_WEB_CLIENT_ID = iri-web
IRI_WEB_CLIENT_SECRET_FILE = /etc/htcondor-iri/web-client-secret
IRI_ADMINS = ops
EOF
cat >"$IRI_SLOT_DIR/etc/users.map" <<EOF
SCITOKENS "$iss,alice-sub" alice
SCITOKENS "$iss,bob-sub" bob
SCITOKENS "$iss,ops-sub" ops
EOF

if ! docker image inspect "${IRI_AP_IMAGE:-iri-ap:dev}" >/dev/null 2>&1; then
    log "building iri-ap:dev"
    "$envdir/env.sh" build
fi
log "starting $ctr (web $base, issuer $iss)"
compose up -d --no-build ap
deadline=$((SECONDS + 180))
until docker exec "$ctr" bash -c '
    test -s /etc/condor/passwords.d/POOL &&
    [[ -n "$(condor_status -schedd -af Name 2>/dev/null)" ]] &&
    [[ -n "$(condor_status -af Name 2>/dev/null)" ]] &&
    [[ -n "$(condor_status -any -const "MyType == \"HTCondorDB\"" -af Name 2>/dev/null)" ]]' >/dev/null 2>&1; do
    ((SECONDS < deadline)) || { log "AP not ready"; exit 1; }
    sleep 2
done
log "AP ready"

docker exec -u 0 "$ctr" bash -ec "
install -d -m 0700 /var/lib/htcondor-iri
printf 'hello from alice\n' > /home/alice/hello.txt; chown alice: /home/alice/hello.txt
printf \"bob's private notes\n\" > /home/bob/notes.txt; chown bob: /home/bob/notes.txt; chmod 600 /home/bob/notes.txt"
docker exec -d "$ctr" bash -c "exec /opt/htcondor-iri/iri-test-issuer serve -listen 0.0.0.0:$WEBUI_ISSUER_PORT -issuer-url $iss \
    -client-secret iri-web=web-secret -keys /var/lib/iri-test-issuer.json >/var/log/condor/IssuerLog 2>&1"
# The server, and a command that restarts it (the live updates' restart test).
docker exec -i -u 0 "$ctr" bash -c 'cat > /usr/local/bin/iri-restart; chmod 755 /usr/local/bin/iri-restart' <<'SH'
#!/bin/bash
# Restarts htcondor-iri serve and waits for it to answer again.
set -u
pkill -TERM -x htcondor-iri || true
for _ in $(seq 1 100); do pgrep -x htcondor-iri >/dev/null || break; sleep 0.1; done
setsid bash -c 'exec /usr/sbin/htcondor-iri serve >>/var/log/condor/IriLog 2>&1' </dev/null >/dev/null 2>&1 &
for _ in $(seq 1 300); do
    port=$(condor_config_val IRI_LISTEN | sed 's/.*://')
    curl -fsS "http://127.0.0.1:$port/api/v2/openapi.json" >/dev/null 2>&1 && exit 0
    sleep 0.2
done
echo "htcondor-iri did not come back" >&2
exit 1
SH
docker exec -d "$ctr" bash -c 'exec /usr/sbin/htcondor-iri serve >>/var/log/condor/IriLog 2>&1'
deadline=$((SECONDS + 60))
until curl -fsS "$base/api/v2/openapi.json" >/dev/null 2>&1 && curl -fsS "$iss/.well-known/openid-configuration" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || { log "server or issuer not up"; docker exec "$ctr" tail -30 /var/log/condor/IriLog >&2 || true; exit 1; }
    sleep 0.5
done
log "server and issuer up"

# --- jobs and tasks through the IRI API, as alice and bob ----------------
mint() {
    curl -fsS -X POST -H 'Content-Type: application/json' \
        -d "{\"sub\":\"$1-sub\",\"aud\":[\"$aud\"],\"lifetime_seconds\":3600}" "$iss/test/mint"
}
api() { # user method path [json body]
    local tok
    tok=$(mint "$1")
    curl -fsS -X "$2" -H "Authorization: Bearer $tok" -H 'Content-Type: application/json' ${4:+-d "$4"} "$base/api/v2$3"
}
first_id() { python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["id"])'; }
compute=$(api alice GET /compute/resources | first_id)
fs=$(api alice POST /filesystem/resources | first_id)
job() { # user name script
    api "$1" POST "/compute/job/$compute" "{\"name\":\"$2\",\"executable\":\"/bin/sh\",\"arguments\":[\"-c\",\"$3\"],\"directory\":\"/home/$1\",\"stdout_path\":\"$2.out\",\"stderr_path\":\"$2.err\"}" >/dev/null
}
tasks=()
task() { # user op json: submit, and remember user:task_id
    local id
    id=$(api "$1" POST "/filesystem/$2/$fs" "$3" | python3 -c 'import json,sys; print(json.load(sys.stdin)["task_id"])')
    tasks+=("$1:$id")
}
job alice webui-alice-ok 'echo ok'
job alice webui-alice-fail 'exit 3'
job alice webui-alice-sleep 'sleep 900'
job bob webui-bob-secret 'sleep 900'
task alice ls '{"path":"/home/alice"}'
task alice view '{"path":"/home/alice/hello.txt"}'
task bob view '{"path":"/home/bob/notes.txt"}'
docker exec "$ctr" condor_reschedule >/dev/null
log "submitted 4 jobs and 3 tasks"

# Each task's owner reads it until it is done, as a client would; the
# server then stores the result in the job ad.
for t in "${tasks[@]}"; do
    deadline=$((SECONDS + 120))
    until [[ "$(api "${t%%:*}" GET "/task/${t#*:}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["status"])')" =~ ^(completed|failed)$ ]]; do
        ((SECONDS < deadline)) || { log "task ${t#*:} not done after 120s"; exit 1; }
        sleep 1
    done
done
log "tasks done"

export BASE_URL=$base ISSUER_URL=$iss EXPECT_ACTIVITY=1
SCHEDD_HOST=$(docker exec "$ctr" condor_config_val FULL_HOSTNAME)
export SCHEDD_HOST
export SCREENSHOT_DIR=${SCREENSHOT_DIR:-$repo/.cache/webui-screenshots/ap}
export RESTART_CMD="docker exec -u 0 $ctr /usr/local/bin/iri-restart"
"$here/run.sh" e2e/admin.spec.ts e2e/webui.spec.ts e2e/live.spec.ts e2e/tryit.spec.ts e2e/files.spec.ts --grep-invert @fixture "$@"
