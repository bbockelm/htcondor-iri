# Run in the CE container as root (after the prelude in run.sh):
# submit one JobSpec through the IRI API as USER, poll it to a final state,
# optionally cancel it once active, and report every hop as KEY=VALUE lines.
#
#   args: USER RESOURCE-NAME SPEC-JSON TIMEOUT [cancel|nowait] [IDEMPOTENCY-KEY]
user=$1 rname=$2 spec=$3 timeout=$4 mode=${5:-} key=${6:-}

rid=$(api "$user" GET /compute/resources | jq -r --arg n "$rname" '.[] | select(.name == $n) | .id')
echo "RID=$rid"
hdr=()
[ -n "$key" ] && hdr=(-H "Idempotency-Key: $key")
resp=$(api_raw "$user" POST "/compute/job/$rid" "$spec" "${hdr[@]}")
code=$(sed -n 's/^HTTP_STATUS=//p' <<<"$resp")
body=$(sed '/^HTTP_STATUS=/d;/^IDEM_REPLY=/d' <<<"$resp")
echo "SUBMIT_STATUS=$code"
echo "SUBMIT_IDEM=$(sed -n 's/^IDEM_REPLY=//p' <<<"$resp")"
echo "SUBMIT_BODY=$(jq -c . <<<"$body" 2>/dev/null || echo "$body")"
id=$(jq -r '.id // empty' <<<"$body" 2>/dev/null)
echo "JOB=$id"
[ -n "$id" ] || exit 0
[ "$mode" = nowait ] && exit 0

states=()
last=""
canceled=no
final=""
deadline=$((SECONDS + timeout))
while ((SECONDS < deadline)); do
	j=$(api "$user" GET "/compute/status/$rid/$id?historical=false")
	s=$(jq -r '.status.state // empty' <<<"$j")
	if [ -n "$s" ] && [ "$s" != "$last" ]; then
		states+=("$s")
		last=$s
	fi
	if [ "$mode" = cancel ] && [ "$s" = active ] && [ $canceled = no ]; then
		echo "CANCEL_STATUS=$(api_raw "$user" DELETE "/compute/cancel/$rid/$id" "" | sed -n 's/^HTTP_STATUS=//p')"
		canceled=yes
	fi
	case $s in completed | failed | canceled | held)
		final=$j
		break ;;
	esac
	sleep 1 # poll interval
done
echo "STATES=${states[*]}"
echo "FINAL=$(jq -c . <<<"${final:-null}")"
[ -n "$final" ] || echo "TIMEOUT=1"

# The batch system's view.
bid=$(jq -r '.status.meta_data.batch_job_id // empty' <<<"$final")
echo "BATCHID=$bid"
if [ -n "$bid" ]; then
	# sacct lags a finished job by a moment.
	wait_for 30 sh -c "sacct -n -X -P -j $bid -o State | grep -Eq 'COMPLETED|FAILED|CANCELLED|TIMEOUT'" || echo "SACCT_TIMEOUT=1"
	sacct -n -X -P -j "$bid" -o User,Account,Partition,NNodes,NCPUS,ReqMem,TimelimitRaw,State,ExitCode | sed 's/^/SACCT=/'
	sacct -n -X -P -j "$bid" -o NodeList | sed 's/^/NODES=/'
	sacct -n -X -P -j "$bid" -o AllocTRES | tr ',' '\n' | sed -n 's/^mem=/ALLOCMEM=/p'
	gid=$( (condor_ce_q -const "RoutedFromJobId == \"$id\"" -af GridJobId; condor_ce_history -const "RoutedFromJobId == \"$id\"" -limit 1 -af GridJobId) 2>/dev/null | head -1)
	sandbox=$(awk '{print $3}' <<<"$gid")
	dbg=$(grep -l -F -- "$sandbox" /home/blahp-debug/*/submit.script 2>/dev/null | head -1)
	[ -n "$dbg" ] && sed -n 's/^#SBATCH /SBATCH=/p' "$dbg" | grep -Ev '^SBATCH=-[oe] '
fi
echo "SRC_AD=$( (condor_ce_q "$id" -af Owner IriJob JobUniverse; condor_ce_history "$id" -limit 1 -af Owner IriJob JobUniverse) 2>/dev/null | head -1)"
true
