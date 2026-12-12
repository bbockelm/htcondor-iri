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
#   HTCONDORDB_REF   build htcondordb from this ref of HTCONDORDB_REPO (default
#                    ~/projects/htcondordb) instead of downloading the release
#                    of the version test/deps/go.mod requires
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
out=${OUT:-$root/.cache/demo}
image=$(awk '$1 == "FROM" && $2 ~ /^htcondor\/mini:/ {print $2}' "$root/test/env/ap/Dockerfile")
[[ -n $image ]] || { echo "no htcondor/mini base in test/env/ap/Dockerfile" >&2; exit 1; }
name=${DEMO_CONTAINER:-iri-demo-test}

mkdir -p "$out"
work=$(mktemp -d)
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}
echo "== building htcondor-iri and the demo test; htcondordb (linux/$goarch)"
(cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$work/htcondor-iri" ./cmd/htcondor-iri)
(cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go test -c -o "$work/demo.test" ./internal/demo)
"$root/test/deps/htcondordb.sh" "$work" linux "$goarch"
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
