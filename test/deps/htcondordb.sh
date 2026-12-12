#!/usr/bin/env bash
# Put htcondordb and htcondordb-cli for GOOS/GOARCH in DIR:
#
#   test/deps/htcondordb.sh DIR [GOOS GOARCH]     (default: the host's)
#
# By default they are the release binaries of the version test/deps/go.mod
# requires, from the release's htcondordb_<version>_<os>_<arch>.tar.gz on
# github.com/htcondor/htcondordb, checked against its SHA256SUMS.txt. The
# download is kept under .cache/htcondordb/<version>/.
#
# HTCONDORDB_REF set: built instead from that ref of HTCONDORDB_REPO
# (default ~/projects/htcondordb), for testing an unreleased commit.
set -euo pipefail

dir=${1:?usage: $0 DIR [GOOS GOARCH]}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
goos=${2:-$(go env GOHOSTOS)}
goarch=${3:-$(go env GOHOSTARCH)}
mkdir -p "$dir"

if [[ -n ${HTCONDORDB_REF:-} ]]; then
	repo=${HTCONDORDB_REPO:-$HOME/projects/htcondordb}
	git -C "$repo" rev-parse -q --verify "$HTCONDORDB_REF^{commit}" >/dev/null || {
		echo "htcondordb: no $HTCONDORDB_REF in $repo (git -C $repo fetch --tags)" >&2
		exit 1
	}
	src=$(mktemp -d)
	trap 'rm -rf "$src"' EXIT
	git -C "$repo" archive "$HTCONDORDB_REF" | tar -x -C "$src"
	(cd "$src" && GOWORK=off GOFLAGS=-mod=mod GOPRIVATE=github.com/bbockelm,github.com/PelicanPlatform \
		CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -o "$src/out/" ./cmd/htcondordb ./cmd/htcondordb-cli)
	cp "$src/out/htcondordb" "$src/out/htcondordb-cli" "$dir/"
	echo "htcondordb $HTCONDORDB_REF ($goos/$goarch, built from $repo) in $dir" >&2
	exit 0
fi

version=$("$here/version.sh" github.com/htcondor/htcondordb)
name=htcondordb_${version}_${goos}_${goarch}
asset=$name.tar.gz
base=https://github.com/htcondor/htcondordb/releases/download/$version
cache=$root/.cache/htcondordb/$version
mkdir -p "$cache"

sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d' ' -f1
}

[[ -s $cache/SHA256SUMS.txt ]] || curl -fsSL --retry 5 -o "$cache/SHA256SUMS.txt" "$base/SHA256SUMS.txt"
want=$(awk -v a="$asset" '$2 == a {print $1}' "$cache/SHA256SUMS.txt")
[[ -n $want ]] || { echo "htcondordb $version: no $asset in SHA256SUMS.txt" >&2; exit 1; }
if [[ ! -s $cache/$asset || $(sha256 "$cache/$asset") != "$want" ]]; then
	curl -fsSL --retry 5 -o "$cache/$asset.part" "$base/$asset"
	got=$(sha256 "$cache/$asset.part")
	if [[ $got != "$want" ]]; then
		rm -f "$cache/$asset.part"
		echo "htcondordb $version: $asset has SHA-256 $got, SHA256SUMS.txt says $want" >&2
		exit 1
	fi
	mv "$cache/$asset.part" "$cache/$asset"
fi
tar -xzf "$cache/$asset" -C "$dir" --strip-components 1 "$name/htcondordb" "$name/htcondordb-cli"
echo "htcondordb $version ($goos/$goarch, release) in $dir" >&2
