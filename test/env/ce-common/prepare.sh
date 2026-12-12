#!/bin/bash
# Snapshot htcondordb (HTCONDORDB_REF, default the tag of the version
# test/deps/go.mod requires) into the build context (gitignored).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
src=${HTCONDORDB_SRC:-$HOME/projects/htcondordb}
mkdir -p "$here/.cache"
ref=${HTCONDORDB_REF:-$("$here/../../deps/version.sh" github.com/htcondor/htcondordb)}
git -C "$src" rev-parse -q --verify "$ref^{commit}" >/dev/null || {
	echo "htcondordb: no $ref in $src (git -C $src fetch --tags)" >&2
	exit 1
}
git -C "$src" archive --format=tar.gz -o "$here/.cache/htcondordb.tar.gz" "$ref"
git -C "$src" rev-parse "$ref" > "$here/.cache/htcondordb.rev"
echo "htcondordb snapshot $(cat "$here/.cache/htcondordb.rev")"
