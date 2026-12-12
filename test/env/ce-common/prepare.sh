#!/bin/bash
# Snapshot htcondordb (HTCONDORDB_REF, default origin/main) into the build
# context (gitignored).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
src=${HTCONDORDB_SRC:-$HOME/projects/htcondordb}
mkdir -p "$here/.cache"
ref=${HTCONDORDB_REF:-origin/main}
git -C "$src" archive --format=tar.gz -o "$here/.cache/htcondordb.tar.gz" "$ref"
git -C "$src" rev-parse "$ref" > "$here/.cache/htcondordb.rev"
echo "htcondordb snapshot $(cat "$here/.cache/htcondordb.rev")"
