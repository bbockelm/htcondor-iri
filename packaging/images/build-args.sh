#!/usr/bin/env bash
# Print the demo image's build arguments, one NAME=VALUE per line:
#
#   HTCONDOR_IMAGE      the htcondor/mini image test/env/ap/Dockerfile names
#   HTCONDORDB_VERSION  the htcondordb release test/deps/go.mod requires
#
#   packaging/images/build-args.sh
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
image=$(awk '$1 == "FROM" && $2 ~ /^htcondor\/mini:/ {print $2}' "$root/test/env/ap/Dockerfile")
[[ -n $image ]] || { echo "no htcondor/mini base in test/env/ap/Dockerfile" >&2; exit 1; }
version=$("$root/test/deps/version.sh" github.com/htcondor/htcondordb)
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+ ]] || { echo "htcondordb version '$version' is not a release tag" >&2; exit 1; }
echo "HTCONDOR_IMAGE=$image"
echo "HTCONDORDB_VERSION=$version"
