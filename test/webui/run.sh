#!/bin/bash
# Browser tests of the web interface (web/e2e, Playwright, headless
# Chromium) against the real Go server and a stub OIDC issuer
# (iri-test-issuer, authorization code flow with PKCE).
#
# Two runs of the same suite:
#   1. fixture: iri-webui-fixtureserver, the server's own web and API
#      handlers built from the same configuration as `htcondor-iri serve`,
#      with htcondordb replaced by fixture.json (jobs and tasks of alice
#      and bob, in the queue and in history). EXPECT_ACTIVITY=1.
#   2. serve: bin/htcondor-iri serve itself, with no schedd: login, admin,
#      docs and API reference; activity answers "unavailable".
#
# Needs: Go, Node.js and web's npm dependencies (make web-install),
# Chromium for Playwright (npx playwright install --with-deps chromium),
# python3, curl, and the web pages built into webui/dist (make web).
# Builds what it runs into a temporary directory, removed on exit.
#
#   RUNS="fixture"        only the first run
#   SCREENSHOT_DIR=dir    a screenshot of each page, per run (dir/<run>/)
#   BASE_URL=... ISSUER_URL=... [EXPECT_ACTIVITY=1] test/webui/run.sh
#                         the suite once, against a server already running
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
GO=${GO:-go}
NPX=${NPX:-npx}
TAGS=${GOTAGS:-embed_web}

playwright() {
    (cd "$repo/web" && "$NPX" playwright test "$@")
}

if [[ -n "${BASE_URL:-}" ]]; then
    export BASE_URL ISSUER_URL EXPECT_ACTIVITY="${EXPECT_ACTIVITY:-0}"
    playwright "$@"
    exit
fi

test -f "$repo/webui/dist/index.html" || { echo "webui/dist has no pages: run make web" >&2; exit 1; }
tmp=$(mktemp -d)
pids=()
stop_all() {
    for p in ${pids[@]+"${pids[@]}"}; do kill "$p" 2>/dev/null || true; done
    for p in ${pids[@]+"${pids[@]}"}; do wait "$p" 2>/dev/null || true; done
    pids=()
}
cleanup() {
    stop_all
    if [[ -z "${KEEP_TMP:-}" ]]; then rm -rf "$tmp"; else echo "kept $tmp"; fi
}
trap cleanup EXIT

(cd "$repo" &&
    "$GO" build -o "$tmp/iri-test-issuer" ./cmd/iri-test-issuer &&
    "$GO" build -tags "$TAGS" -o "$tmp/htcondor-iri" ./cmd/htcondor-iri &&
    "$GO" build -tags "$TAGS" -o "$tmp/iri-webui-fixtureserver" ./test/webui/fixtureserver)

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }

# wait_up URL...: poll until every URL answers, with a deadline.
wait_up() {
    local deadline=$((SECONDS + 30))
    for u in "$@"; do
        until curl -sf -o /dev/null "$u"; do
            if ((SECONDS >= deadline)); then
                echo "not up: $u" >&2
                tail -20 "$tmp"/*.log >&2 || true
                return 1
            fi
            sleep 0.2
        done
    done
}

# start_run NAME: issuer and server for one run; sets BASE_URL, ISSUER_URL.
start_run() {
    local name=$1 dir=$tmp/$1
    mkdir -p "$dir"
    local iss_port web_port
    iss_port=$(free_port)
    web_port=$(free_port)
    ISSUER_URL=http://127.0.0.1:$iss_port
    BASE_URL=http://localhost:$web_port
    "$tmp/iri-test-issuer" serve -listen "127.0.0.1:$iss_port" -keys "$dir/keys.json" \
        -client-secret iri-web=web-secret >"$tmp/$name-issuer.log" 2>&1 &
    pids+=($!)
    cat >"$dir/users.map" <<MAP
SCITOKENS "$ISSUER_URL,alice-sub" alice
SCITOKENS "$ISSUER_URL,bob-sub" bob
SCITOKENS "$ISSUER_URL,ops-sub" ops
MAP
    printf 'web-secret\n' >"$dir/web-secret"
    chmod 600 "$dir/web-secret"
    cat >"$dir/condor_config" <<CONF
IRI_LISTEN = 127.0.0.1:$web_port
# Plain HTTP: the test does not use the host's HTCondor certificate.
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
# Standard error goes to the server log the script reads.
IRI_LOG =
IRI_PUBLIC_URL = $BASE_URL
IRI_FACILITY_NAME = Web Test Facility
IRI_FACILITY_SHORT_NAME = webtest
IRI_SCHEDD_NAME = ap.webtest.test
IRI_STATUS_STORE = memory
IRI_STATE_DIR = $dir/state
IRI_DROP_PRIVILEGES = false
IRI_AUTH_stub_TYPE = oidc
IRI_AUTH_stub_ISSUER = $ISSUER_URL
IRI_AUTH_stub_AUDIENCE = https://iri.test
IRI_AUTH_stub_MAPFILE = $dir/users.map
# Identity links: identities of the stub issuer the mapfile does not list
# map through links; a public link client proves them by a fresh login.
IRI_AUTH_stub_LINKS = true
IRI_AUTH_stub_LINK_CLIENT_ID = iri-link
# A provider that takes links but offers no login for them (a key set and
# no discovery document): users cannot link it.
IRI_AUTH_PROVIDERS = stub tokens
IRI_AUTH_tokens_TYPE = oidc
IRI_AUTH_tokens_ISSUER = $ISSUER_URL/tokens
IRI_AUTH_tokens_AUDIENCE = https://iri.test
IRI_AUTH_tokens_JWKS_URL = $ISSUER_URL/jwks
IRI_AUTH_tokens_LINKS = true
# No schedd to read user records from, and no htcondordb for the links.
IRI_ACCOUNT_DIRECTORY_CHECK = false
IRI_IDENTITY_STORE = memory
IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = stub
IRI_WEB_CLIENT_ID = iri-web
IRI_WEB_CLIENT_SECRET_FILE = $dir/web-secret
IRI_ADMINS = ops
# Every page, and the banner each page reads, reaches the server from
# 127.0.0.1: one address for the per-address request limit.
IRI_RATE_LIMIT_CLIENT_RATE = 200
IRI_RATE_LIMIT_CLIENT_BURST = 2000
CONF
    case $name in
    fixture)
        # A compute resource for the fixture server's in-memory backend
        # (test jobs); serve, with no schedd, has none.
        echo "IRI_COMPUTE_RESOURCES = pool" >>"$dir/condor_config"
        "$tmp/iri-webui-fixtureserver" -config "$dir/condor_config" -fixture "$here/fixture.json" >"$tmp/$name-server.log" 2>&1 &
        EXPECT_ACTIVITY=1
        ;;
    serve)
        CONDOR_CONFIG=$dir/condor_config "$tmp/htcondor-iri" serve >"$tmp/$name-server.log" 2>&1 &
        EXPECT_ACTIVITY=0
        ;;
    esac
    pids+=($!)
    wait_up "$BASE_URL/web/api/info" "$ISSUER_URL/.well-known/openid-configuration"
    export BASE_URL ISSUER_URL EXPECT_ACTIVITY
}

status=0
for run in ${RUNS:-fixture serve}; do
    echo "=== run: $run"
    start_run "$run"
    if [[ -n "${SCREENSHOT_DIR:-}" ]]; then export SCREENSHOT_DIR_RUN=$SCREENSHOT_DIR/$run; fi
    if ! SCREENSHOT_DIR=${SCREENSHOT_DIR_RUN:-} playwright e2e/admin.spec.ts e2e/webui.spec.ts e2e/docs.spec.ts e2e/dashboard.spec.ts e2e/identities.spec.ts e2e/info.spec.ts "$@"; then
        status=1
        echo "--- $run server log (tail)" >&2
        tail -30 "$tmp/$run-server.log" >&2 || true
    fi
    stop_all
done
exit $status
