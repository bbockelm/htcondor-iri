#!/bin/bash
# Write .cache/htcondordb/ (gitignored) for the Dockerfile: `version`, the
# htcondordb release test/deps/go.mod requires, and
# test/lib/htcondordb-release.sh, with which the image build downloads it.
# With HTCONDORDB_REF set: also that ref of HTCONDORDB_SRC (default
# HTCONDORDB_REPO, else ~/projects/htcondordb) as source.tar.gz, which the
# image build compiles instead.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
d=$here/.cache/htcondordb
rm -rf "$d" "$here/.cache/htcondordb.tar.gz" "$here/.cache/htcondordb.rev"
mkdir -p "$d"
cp "$here/../../lib/htcondordb-release.sh" "$d/"
if [[ -z ${HTCONDORDB_REF:-} ]]; then
	"$here/../../deps/version.sh" github.com/htcondor/htcondordb >"$d/version"
	echo "htcondordb: release $(cat "$d/version")"
	exit 0
fi
src=${HTCONDORDB_SRC:-${HTCONDORDB_REPO:-$HOME/projects/htcondordb}}
git -C "$src" rev-parse -q --verify "$HTCONDORDB_REF^{commit}" >/dev/null || {
	echo "htcondordb: no $HTCONDORDB_REF in $src (git -C $src fetch --tags)" >&2
	exit 1
}
git -C "$src" archive --format=tar.gz -o "$d/source.tar.gz" "$HTCONDORDB_REF"
git -C "$src" describe --tags --always "$HTCONDORDB_REF" >"$d/version"
echo "htcondordb: source $HTCONDORDB_REF = $(cat "$d/version")"
