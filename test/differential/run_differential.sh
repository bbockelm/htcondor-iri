#!/usr/bin/env bash
# Diff the recorded exchanges of two run_all.sh outputs, runner by runner.
#
#   run_differential.sh OURS_OUT_DIR REFERENCE_OUT_DIR [diff.py options...]
#
# Compares toolkit, generated and examples (the client runs). Each pair must
# have exchanges on both sides, or that pair is INVALID. Differences about the
# operations in test/contract/unimplemented.txt are excused; exit 0 only when
# every other difference matches differences.md.
. "$(dirname "$0")/../lib/common.sh"

[ $# -ge 2 ] || die "usage: $0 OURS_OUT_DIR REFERENCE_OUT_DIR [diff.py options]"
ours=$1
ref=$2
shift 2
docs=$(fetch_src iri-facility-api-docs "$IRI_DOCS_REPO" "$IRI_DOCS_COMMIT")
venv=$(ensure_venv validator "$HARNESS_DIR/contract/requirements.lock")
rc=0
for r in toolkit generated examples; do
	log "=== $r ==="
	set +e
	"$venv/bin/python" -I "$HARNESS_DIR/differential/diff.py" "$ours/$r" "$ref/$r" \
		--official-schema "$docs/specification-v2/openapi/all_spec_v2.yaml" \
		--unimplemented "$HARNESS_DIR/contract/unimplemented.txt" --out "$ours/$r.differences.json" "$@"
	prc=$?
	set -e
	[ "$prc" -eq 0 ] || rc=1
done
exit "$rc"
