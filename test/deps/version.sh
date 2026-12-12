#!/usr/bin/env bash
# Print the version test/deps/go.mod requires for MODULE, e.g.
#
#   test/deps/version.sh github.com/htcondor/htcondordb    ->  v0.36.1
#
# The version is also the module's git tag.
set -euo pipefail
module=${1:?usage: $0 MODULE}
cd "$(dirname "$0")"
GOWORK=off go list -m -f '{{.Version}}' "$module"
