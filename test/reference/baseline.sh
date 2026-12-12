#!/usr/bin/env bash
# The reference baseline the differential compares against: every
# run_all.sh runner against the reference implementation (up.sh), into
# OUT_DIR (default $HCACHE/baseline-reference, where
# test/integration/clients/run.sh looks for it).
#
#   baseline.sh [OUT_DIR]
#
# The reference's own runner verdicts are recorded in OUT_DIR/summary.json,
# not gated on; run_differential.sh marks a pair INVALID when either side
# recorded no exchanges. Exits non-zero only when a runner left no output.
# shellcheck source=../lib/common.sh
. "$(dirname "$0")/../lib/common.sh"

out=${1:-$HCACHE/baseline-reference}
rm -rf "$out"
"$HARNESS_DIR/reference/up.sh"
trap '"$HARNESS_DIR/reference/down.sh" || true' EXIT
# shellcheck disable=SC1091
. "$HCACHE/reference.env"
"$HARNESS_DIR/run_all.sh" "$IRI_BASE_URL" "$IRI_TOKEN" "$out" || true
for r in toolkit generated examples; do
	n=$(exchange_count "$out/$r")
	log "baseline $r: $n exchanges"
	[ "$n" -gt 0 ] || die "baseline $r recorded no exchanges"
done
