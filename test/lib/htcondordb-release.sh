#!/usr/bin/env bash
# Download htcondordb's release for OS and ARCH (Go names: linux, darwin;
# amd64, arm64) at VERSION (default: the version test/deps/go.mod requires),
# check it against the release's SHA256SUMS.txt, and print its path.
#
#   test/lib/htcondordb-release.sh linux arm64 [VERSION]
#       the tarball's binaries; prints the htcondordb binary's path
#       (htcondordb-cli is beside it)
#   test/lib/htcondordb-release.sh -rpm linux arm64 [VERSION]
#       the RPM (it also carries the package's 50-htcondordb.conf); prints
#       its path
#
# Releases are cached in HTCONDORDB_CACHE (default .cache/htcondordb)
# under <version>/. The image builds run this script with an explicit
# VERSION, which needs no Go.
set -euo pipefail

rpm=false
if [[ ${1:-} == -rpm ]]; then
	rpm=true
	shift
fi
os=${1:?usage: $0 [-rpm] OS ARCH [VERSION]}
arch=${2:?usage: $0 [-rpm] OS ARCH [VERSION]}
root=$(cd "$(dirname "$0")/../.." && pwd)
version=${3:-$("$root/test/deps/version.sh" github.com/htcondor/htcondordb)}
repo=${HTCONDORDB_URL:-https://github.com/htcondor/htcondordb}
cache=${HTCONDORDB_CACHE:-$root/.cache/htcondordb}/$version
dest=$cache/${os}_$arch
bin=$dest/htcondordb

sha256() {
	if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}

if ! $rpm && [[ -x $bin ]]; then
	echo "$bin"
	exit 0
fi
mkdir -p "$cache"
sums=$cache/SHA256SUMS.txt
[[ -s $sums ]] || curl -fsSL --retry 5 -o "$sums" "$repo/releases/download/$version/SHA256SUMS.txt"

if $rpm; then
	[[ $os == linux ]] || { echo "htcondordb: RPMs are for linux, not $os" >&2; exit 1; }
	case $arch in
	amd64) rarch=x86_64 ;;
	arm64) rarch=aarch64 ;;
	*) echo "htcondordb: no RPM for $arch" >&2; exit 1 ;;
	esac
	# htcondordb-<version without v>-<release>.<arch>.rpm
	asset=$(awk -v p="htcondordb-${version#v}-" -v s=".$rarch.rpm" \
		'index($2, p) == 1 && substr($2, length($2) - length(s) + 1) == s {print $2}' "$sums")
	[[ -n $asset && $asset != *$'\n'* ]] || { echo "htcondordb $version: no single $rarch RPM in SHA256SUMS.txt" >&2; exit 1; }
else
	asset=htcondordb_${version}_${os}_$arch.tar.gz
fi
want=$(awk -v f="$asset" '$2 == f {print $1}' "$sums")
[[ -n $want ]] || { echo "htcondordb $version: no $asset in SHA256SUMS.txt" >&2; exit 1; }

file=$cache/$asset
if [[ ! -s $file || $(sha256 "$file") != "$want" ]]; then
	curl -fsSL --retry 5 -o "$file.part" "$repo/releases/download/$version/$asset"
	got=$(sha256 "$file.part")
	if [[ $got != "$want" ]]; then
		rm -f "$file.part"
		echo "$asset: checksum $got does not match SHA256SUMS.txt ($want)" >&2
		exit 1
	fi
	mv "$file.part" "$file"
fi
if $rpm; then
	echo "$file"
	exit 0
fi
mkdir -p "$dest"
tar -xzf "$file" -C "$dest" --strip-components 1
[[ -x $bin ]] || { echo "$asset has no htcondordb" >&2; exit 1; }
echo "$bin"
