#!/bin/bash
# Snapshot htcondordb origin/main into the build context (gitignored).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
src=${HTCONDORDB_SRC:-$HOME/projects/htcondordb}
mkdir -p "$here/.cache"
git -C "$src" archive --format=tar.gz -o "$here/.cache/htcondordb.tar.gz" origin/main
git -C "$src" rev-parse origin/main > "$here/.cache/htcondordb.rev"
echo "htcondordb snapshot $(cat "$here/.cache/htcondordb.rev")"
