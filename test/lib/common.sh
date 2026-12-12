# Shared helpers for the client harness. Source it; do not execute it.
#
#   HARNESS_DIR  test/ in this checkout
#   REPO_DIR     the checkout root
#   HCACHE       cache for clones, venvs and run outputs (default .cache/harness, gitignored)

set -euo pipefail

HARNESS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
REPO_DIR="$(cd "$HARNESS_DIR/.." && pwd)"
HCACHE="${IRI_HARNESS_CACHE:-$REPO_DIR/.cache/harness}"
mkdir -p "$HCACHE"

# shellcheck source=../pins.env
. "$HARNESS_DIR/pins.env"

UV_VERSION=0.9.18
PYTHON_VERSION="${IRI_HARNESS_PYTHON_VERSION:-3.13}"
export UV_CACHE_DIR="$HCACHE/uv-cache"
export UV_PYTHON_INSTALL_DIR="$HCACHE/uv-python"

log() { printf '[harness] %s\n' "$*" >&2; }
die() { printf '[harness] ERROR: %s\n' "$*" >&2; exit 1; }

# fetch_src NAME REPO COMMIT -> prints the checkout path.
# A shallow fetch of exactly COMMIT into $HCACHE/src/NAME; refuses a checkout at another commit.
fetch_src() {
	local name=$1 repo=$2 commit=$3 dir="$HCACHE/src/$1"
	if [ -d "$dir/.git" ]; then
		local have
		have=$(git -C "$dir" rev-parse HEAD)
		if [ "$have" = "$commit" ] && [ -z "$(git -C "$dir" status --porcelain)" ]; then
			echo "$dir"
			return
		fi
		log "$name: $dir is at $have (or dirty), refetching $commit"
		rm -rf "$dir"
	fi
	mkdir -p "$dir"
	git -C "$dir" init -q
	git -C "$dir" -c protocol.version=2 fetch -q --depth 1 "$repo" "$commit" >&2
	git -C "$dir" -c advice.detachedHead=false checkout -q FETCH_HEAD
	[ "$(git -C "$dir" rev-parse HEAD)" = "$commit" ] || die "$name: checkout is not $commit"
	log "$name: $repo @ ${commit:0:12}"
	echo "$dir"
}

# uv_bin -> path to a pinned uv, installed into a bootstrap venv on first use.
uv_bin() {
	local b="$HCACHE/bootstrap"
	if [ ! -x "$b/bin/uv" ] || [ "$("$b/bin/uv" --version | awk '{print $2}')" != "$UV_VERSION" ]; then
		local py
		py=$(command -v python3) || die "python3 not found"
		"$py" -m venv "$b" >&2
		"$b/bin/pip" install -q --disable-pip-version-check "uv==$UV_VERSION" >&2
	fi
	echo "$b/bin/uv"
}

# ensure_venv NAME LOCKFILE -> prints the venv path. Recreated whenever the lock file changes.
ensure_venv() {
	local name=$1 lock=$2 venv="$HCACHE/venv/$1" uv stamp
	uv=$(uv_bin)
	stamp=$(shasum -a 256 "$lock" | awk '{print $1}')
	if [ -f "$venv/.lock-sha256" ] && [ "$(cat "$venv/.lock-sha256")" = "$stamp" ]; then
		echo "$venv"
		return
	fi
	rm -rf "$venv"
	"$uv" venv -q --python "$PYTHON_VERSION" "$venv" >&2
	"$uv" pip sync -q --python "$venv/bin/python" --require-hashes "$lock" >&2
	echo "$stamp" >"$venv/.lock-sha256"
	log "venv $name ready ($("$venv/bin/python" --version))"
	echo "$venv"
}

# new_run_dir KIND -> a fresh, timestamped output directory under $HCACHE/runs.
new_run_dir() {
	local d
	d="$HCACHE/runs/$1-$(date -u +%Y%m%dT%H%M%SZ)-$$"
	mkdir -p "$d"
	echo "$d"
}
