#!/bin/bash
# Build, start and stop the `ap` test environment.
#
#   ./env.sh build   build iri-ap:dev (IRI_AP_IMAGE), with the htcondordb release test/deps/go.mod pins
#   ./env.sh up      build if needed, start, and wait for the pool to be ready
#   ./env.sh wait    wait for the pool to be ready
#   ./env.sh down    stop and remove containers, network and volumes
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
cd "$here"
# HTCONDORDB_REF: build htcondordb from this ref of HTCONDORDB_REPO (default
# ~/projects/htcondordb). Unset: the image installs the release of the
# version test/deps/go.mod requires.
HTCONDORDB_REPO=${HTCONDORDB_REPO:-$HOME/projects/htcondordb}
HTCONDORDB_REF=${HTCONDORDB_REF:-}
# The AP container's name; set it (with a compose override, see README) to
# run a second copy of the environment beside the first.
AP_CONTAINER=${IRI_AP_CONTAINER:-iri-ap-ap}

# Write .build/htcondordb/ for the Dockerfile: `version` and
# test/lib/htcondordb-release.sh, and with HTCONDORDB_REF a snapshot of that
# ref's committed tree as source.tar.gz.
snapshot() {
    local d=$here/.build/htcondordb
    mkdir -p .build/firsttests iri
    rm -rf "$d" "$here/.build/htcondordb.tar.gz"
    mkdir -p "$d"
    cp "$here/../../lib/htcondordb-release.sh" "$d/"
    if [[ -z $HTCONDORDB_REF ]]; then
        "$here/../../deps/version.sh" github.com/htcondor/htcondordb > "$d/version"
        echo "htcondordb: release $(cat "$d/version")"
        return
    fi
    git -C "$HTCONDORDB_REPO" rev-parse -q --verify "$HTCONDORDB_REF^{commit}" >/dev/null || {
        echo "htcondordb: no $HTCONDORDB_REF in $HTCONDORDB_REPO (git -C $HTCONDORDB_REPO fetch --tags)" >&2
        return 1
    }
    git -C "$HTCONDORDB_REPO" archive --format=tar.gz -o "$d/source.tar.gz" "$HTCONDORDB_REF"
    git -C "$HTCONDORDB_REPO" describe --tags --always "$HTCONDORDB_REF" > "$d/version"
    echo "htcondordb: source $HTCONDORDB_REF = $(cat "$d/version")"
}

# Poll until the schedd, startd and htcondordb have advertised and the
# signing key exists, with a deadline.
wait_ready() {
    local deadline=$((SECONDS + ${WAIT_TIMEOUT:-180}))
    while (( SECONDS < deadline )); do
        if docker exec "$AP_CONTAINER" bash -c '
            test -s /etc/condor/passwords.d/POOL &&
            [[ -n "$(condor_status -schedd -af Name 2>/dev/null)" ]] &&
            [[ -n "$(condor_status -af Name 2>/dev/null)" ]] &&
            [[ -n "$(condor_status -any -const "MyType == \"HTCondorDB\"" -af Name 2>/dev/null)" ]]
        ' >/dev/null 2>&1; then
            echo "ap ready"
            return 0
        fi
        sleep 2
    done
    echo "ap not ready after ${WAIT_TIMEOUT:-180}s" >&2
    docker exec "$AP_CONTAINER" bash -c 'condor_status -any -af MyType Name; tail -20 /var/log/condor/MasterLog' >&2 || true
    return 1
}

case "${1:-}" in
build)
    snapshot
    docker compose build
    ;;
up)
    snapshot
    docker compose up -d --build
    wait_ready
    ;;
wait)
    wait_ready
    ;;
down)
    docker compose down -v --remove-orphans
    ;;
*)
    echo "usage: $0 build|up|wait|down" >&2
    exit 2
    ;;
esac
