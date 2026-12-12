#!/usr/bin/env bash
# TestDemo (internal/demo) on Linux: `htcondor-iri demo` in the AP test
# image's HTCondor (test/env/ap/Dockerfile's htcondor/mini base), run as an
# ordinary user. The browser part does not run here.
#
#   test/demo/run.sh
#
# Results in .cache/demo (OUT): test.txt, the test's verbose output.
#
# Environment:
#   HTCONDORDB_REPO  htcondordb checkout to build from (default ~/projects/htcondordb)
#   HTCONDORDB_REF   its ref (default the tag of the version test/deps/go.mod requires)
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
out=${OUT:-$root/.cache/demo}
HTCONDORDB_REPO=${HTCONDORDB_REPO:-$HOME/projects/htcondordb}
HTCONDORDB_REF=${HTCONDORDB_REF:-$("$root/test/deps/version.sh" github.com/htcondor/htcondordb)}
image=$(awk '$1 == "FROM" && $2 ~ /^htcondor\/mini:/ {print $2}' "$root/test/env/ap/Dockerfile")
[[ -n $image ]] || { echo "no htcondor/mini base in test/env/ap/Dockerfile" >&2; exit 1; }
name=${DEMO_CONTAINER:-iri-demo-test}

mkdir -p "$out"
work=$(mktemp -d)
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}
echo "== building htcondor-iri, the demo test and htcondordb $HTCONDORDB_REF (linux/$goarch)"
export GOOS=linux GOARCH=$goarch CGO_ENABLED=0
(cd "$root" && go build -o "$work/htcondor-iri" ./cmd/htcondor-iri)
(cd "$root" && go test -c -o "$work/demo.test" ./internal/demo)
mkdir -p "$work/src"
git -C "$HTCONDORDB_REPO" archive "$HTCONDORDB_REF" | tar -x -C "$work/src"
(cd "$work/src" && GOWORK=off GOFLAGS=-mod=mod GOPRIVATE=github.com/bbockelm,github.com/PelicanPlatform \
    go build -trimpath -o "$work/htcondordb" ./cmd/htcondordb)
chmod -R a+rX "$work"

echo "== TestDemo in $image as an ordinary user"
set +e
docker run --rm --name "$name" -v "$work:/opt/demo:ro" --entrypoint /bin/bash "$image" -c '
    useradd -m demo &&
    su - demo -c "cd /tmp && PATH=/usr/sbin:/usr/bin:/bin IRI_DEMO_BINARY=/opt/demo/htcondor-iri \
        IRI_DEMO_HTCONDORDB=/opt/demo/htcondordb /opt/demo/demo.test -test.run TestDemo -test.v -test.count=1"
' 2>&1 | tee "$out/test.txt"
rc=${PIPESTATUS[0]}
set -e
# The test must have run, not skipped.
if ((rc == 0)) && ! grep -q -- '--- PASS: TestDemo' "$out/test.txt"; then
    echo "TestDemo did not pass (skipped?)" >&2
    rc=1
fi
grep -E 'checks passed|--- (PASS|FAIL|SKIP): TestDemo' "$out/test.txt" || true
exit "$rc"
