#!/bin/sh
# Runs the fsop tests on Linux as an unprivileged user, so that the kernel's
# permission checks apply, with a root-owned tree for TestForeignFiles.
# Run from the repository root:
#
#	docker run --rm -v "$PWD":/src:ro -v "$(go env GOMODCACHE)":/gomod:ro \
#		golang:1.26-bookworm sh /src/fsop/testdata/linux-permissions.sh
set -eu
export GOMODCACHE=/gomod GOFLAGS=-mod=readonly GOPROXY=off GOTOOLCHAIN=local GOCACHE=/tmp/gocache
cd /src
go test -c -o /tmp/fsop.test ./fsop
chmod 755 /tmp/fsop.test

useradd -m -u 2001 fsopuser
R=/srv/foreign
mkdir -p "$R/root-dir" "$R/pubdir" "$R/user"
echo "root secret" >"$R/root-secret.txt"
echo "in root dir" >"$R/root-dir/f.txt"
echo "public" >"$R/public.txt"
echo "in pubdir" >"$R/pubdir/f.txt"
echo "mine" >"$R/user/mine.txt"
tar -czf "$R/user/a.tar.gz" -C "$R/user" mine.txt
chmod 755 "$R" "$R/pubdir"
chmod 700 "$R/root-dir"
chmod 600 "$R/root-secret.txt"
chmod 644 "$R/public.txt" "$R/pubdir/f.txt"
chown -R fsopuser: "$R/user"

cd /src/fsop
echo "== as $(runuser -u fsopuser -- id)"
runuser -u fsopuser -- env HOME=/home/fsopuser TMPDIR=/tmp FSOP_FOREIGN_ROOT="$R" \
	/tmp/fsop.test -test.v -test.count=1 >/tmp/user.log 2>&1 && rc=0 || rc=$?
echo "exit $rc"
echo "top-level: $(grep -c '^--- PASS' /tmp/user.log) passed, $(grep -c '^--- FAIL' /tmp/user.log) failed, $(grep -c '^--- SKIP' /tmp/user.log) skipped"
echo "all levels: $(grep -c -- '--- PASS' /tmp/user.log) passed, $(grep -c -- '--- FAIL' /tmp/user.log) failed, $(grep -c -- '--- SKIP' /tmp/user.log) skipped"
grep -E -- '--- (FAIL|SKIP)' /tmp/user.log || true
grep -E -A4 -- '--- FAIL' /tmp/user.log | head -60 || true
grep -E -- '--- (PASS|FAIL): TestForeignFiles' /tmp/user.log
tail -1 /tmp/user.log
exit $rc
