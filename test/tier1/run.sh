#!/usr/bin/env bash
# The tier-1 integration tests (test/tier1/packages) on Linux: each
# package's test binary in the AP test image's HTCondor
# (test/env/ap/Dockerfile's htcondor/mini base), run as an ordinary user
# with IRI_REQUIRE_CONDOR=1. CI runs this on every pull request and push.
#
#   test/tier1/run.sh [go test flags, e.g. -test.run TestCompute]
#
# Results in OUT (default .cache/tier1): <package>.txt, each package's
# verbose test output, and logs/<package>/, the HTCondor and server logs.
#
# Environment:
#   IRI_TEST_HTCONDORDB_LINUX  a Linux htcondordb binary for the Docker host's
#                              architecture (default: the release binary of
#                              the version test/deps/go.mod requires, from
#                              test/lib/htcondordb-release.sh)
#   IRI_TEST_GOARCH            the architecture (default: the Docker host's)
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
out=${OUT:-$root/.cache/tier1}
image=$(awk '$1 == "FROM" && $2 ~ /^htcondor\/mini:/ {print $2}' "$root/test/env/ap/Dockerfile")
[[ -n $image ]] || { echo "no htcondor/mini base in test/env/ap/Dockerfile" >&2; exit 1; }
name=${TIER1_CONTAINER:-iri-tier1-test}
pkgs=()
while IFS= read -r p; do pkgs+=("$p"); done < <(grep -v '^#' "$here/packages" | grep .)

rm -rf "$out"
mkdir -p "$out/logs"
work=$(mktemp -d)
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}
db=${IRI_TEST_HTCONDORDB_LINUX:-$("$root/test/lib/htcondordb-release.sh" linux "$goarch")}
echo "== building htcondor-iri and ${#pkgs[@]} test binaries (linux/$goarch); htcondordb $db"
cp "$db" "$work/htcondordb"
(
	cd "$root"
	export GOOS=linux GOARCH=$goarch CGO_ENABLED=0
	go build -o "$work/htcondor-iri" ./cmd/htcondor-iri
	for p in "${pkgs[@]}"; do
		go test -c -o "$work/$(basename "$p").test" "$p"
	done
)
chmod -R a+rX "$work"
chmod 0777 "$out" "$out/logs"

# One test binary per package, each from a directory named for it, so its
# logs land in logs/<package>.
script='set -u; rc=0
for t in /opt/tier1/*.test; do
	n=$(basename "$t" .test)
	echo "== $n"
	start=$SECONDS
	mkdir -p /tmp/$n
	(cd /tmp/$n && PATH=/usr/sbin:/usr/bin:/bin IRI_REQUIRE_CONDOR=1 \
		IRI_TEST_BINARY=/opt/tier1/htcondor-iri IRI_TEST_HTCONDORDB=/opt/tier1/htcondordb \
		IRI_TEST_LOG_DIR=/out/logs "$t" -test.v -test.count=1 "$@") > /out/$n.txt 2>&1 || rc=1
	echo "$n: $((SECONDS - start))s"
done
exit $rc'
echo "== ${pkgs[*]} in $image as an ordinary user"
# The host user's uid, unless the image already has an account with it
# (GitHub's runner is 1001, which htcondor/mini uses): /out is world-writable.
uid=$(id -u)
((uid != 0)) || uid=1000
args=
(($# == 0)) || args="-- tier1 $(printf '%q ' "$@")"
set +e
docker run --rm --name "$name" -v "$work:/opt/tier1:ro" -v "$out:/out" --entrypoint /bin/bash "$image" -c "
	if getent passwd $uid >/dev/null; then useradd -m tier1; else useradd -m -u $uid tier1; fi &&
		su tier1 -s /bin/bash -c $(printf '%q' "$script") $args
"
rc=$?
set -e

# Every package must have passed, with tests that ran rather than skipped.
for p in "${pkgs[@]}"; do
	n=$(basename "$p")
	f=$out/$n.txt
	passed=$(grep -c -- '^--- PASS' "$f" 2>/dev/null || true)
	skipped=$(grep -c -- '--- SKIP' "$f" 2>/dev/null || true)
	if ! grep -qx PASS "$f" 2>/dev/null; then
		echo "$n: FAIL (see $f)" >&2
		rc=1
	elif ((passed == 0 || skipped > 0)); then
		echo "$n: $passed passed, $skipped skipped: every test must run" >&2
		rc=1
	else
		echo "$n: $passed tests passed"
	fi
	grep -E -- '--- (FAIL|SKIP)|checks, |checks passed' "$f" || true
done
exit "$rc"
