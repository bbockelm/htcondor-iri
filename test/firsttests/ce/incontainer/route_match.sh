# Route check for a would-be job: build the job ad with `condor_ce_submit -dump`
# (nothing is submitted), set Owner, and ask condor_ce_job_router_info which
# route it would take.
#   args: SUBMIT-LINES (newline-separated, added before `queue`); default universe vanilla
# Prints the tool's output, then MATCH_ROUTE=<route or empty> and CANDIDATES=<n>.
extra=$1
work=$(mktemp -d)
cd "$work" || exit 1
{
	echo "executable = /bin/true"
	echo "transfer_executable = false"
	printf '%s\n' "$extra"
	echo "queue"
} > would.sub
condor_ce_submit -dump would.ad would.sub >/dev/null 2>&1 || { echo "DUMP_FAILED=1"; exit 1; }
# -dump leaves Owner undefined, and the router never considers a job without an
# Owner (its umbrella constraint has `target.Owner isnt Undefined`).
if [ "${KEEP_UNDEFINED_OWNER:-}" != 1 ]; then
	sed -i "s/^Owner=undefined\$/Owner=\"$(id -un)\"/" would.ad
fi
# Without -diagnostic the tool prints only its banner, match or no match.
out=$(condor_ce_job_router_info -match-jobs -diagnostic -jobads would.ad 2>&1)
rc=$?
printf '%s\n' "$out" | sed 's/^/TOOL|/'
echo "TOOL_RC=$rc"
echo "MATCH_ROUTE=$(printf '%s\n' "$out" | sed -n 's/^Found candidate job src=[^,]*,route=\(.*\)$/\1/p' | head -1)"
echo "CANDIDATES=$(printf '%s\n' "$out" | sed -n 's/^\([0-9][0-9]*\) candidate jobs found$/\1/p' | tail -1)"
rm -rf "$work"
