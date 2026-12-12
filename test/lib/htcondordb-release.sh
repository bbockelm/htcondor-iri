#!/usr/bin/env bash
# Download htcondordb's release binary for OS and ARCH (Go names: linux,
# darwin; amd64, arm64) at VERSION (default: the version test/deps/go.mod
# requires), check it against the release's SHA256SUMS.txt, and print the
# path of the htcondordb binary.
#
#   test/lib/htcondordb-release.sh linux arm64 [VERSION]
#
# Releases are cached in .cache/htcondordb/<version>/<os>_<arch>.
set -euo pipefail

os=${1:?usage: $0 OS ARCH [VERSION]}
arch=${2:?usage: $0 OS ARCH [VERSION]}
root=$(cd "$(dirname "$0")/../.." && pwd)
version=${3:-$("$root/test/deps/version.sh" github.com/htcondor/htcondordb)}
repo=${HTCONDORDB_URL:-https://github.com/htcondor/htcondordb}
dest=$root/.cache/htcondordb/$version/${os}_$arch
bin=$dest/htcondordb

if [[ -x $bin ]]; then
	echo "$bin"
	exit 0
fi
tarball=htcondordb_${version}_${os}_$arch.tar.gz
dl=$(mktemp -d)
trap 'rm -rf "$dl"' EXIT
curl -fsSL -o "$dl/$tarball" "$repo/releases/download/$version/$tarball"
curl -fsSL -o "$dl/SHA256SUMS.txt" "$repo/releases/download/$version/SHA256SUMS.txt"
want=$(awk -v f="$tarball" '$2 == f {print $1}' "$dl/SHA256SUMS.txt")
if command -v sha256sum >/dev/null; then
	got=$(sha256sum "$dl/$tarball" | awk '{print $1}')
else
	got=$(shasum -a 256 "$dl/$tarball" | awk '{print $1}')
fi
if [[ -z $want || $want != "$got" ]]; then
	echo "$tarball: checksum ${got} does not match SHA256SUMS.txt (${want:-none})" >&2
	exit 1
fi
mkdir -p "$dest"
tar -xzf "$dl/$tarball" -C "$dest" --strip-components 1
[[ -x $bin ]] || { echo "$tarball has no htcondordb" >&2; exit 1; }
echo "$bin"
