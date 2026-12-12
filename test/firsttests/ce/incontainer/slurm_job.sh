# Submit one CE source job as the calling user, locally and without spooling,
# with initialdir/output/error under $HOME/ft/NAME on the shared /home, and
# report what happened at each hop as KEY=VALUE lines.
#   args: NAME TIMEOUT SUBMIT-LINES (newline-separated, added before `queue`)
name=$1 timeout=$2 extra=$3
dir=$HOME/ft/$name
rm -rf "$dir" && mkdir -p "$dir" && cd "$dir" || exit 1
cat > run.sh <<'EOS'
#!/bin/sh
echo "OUT host=$(hostname -s) user=$(id -un) cwd=$(pwd)"
echo "ERR host=$(hostname -s)" >&2
echo rel > rel.txt
EOS
chmod +x run.sh
{
	echo "universe = vanilla"
	echo "executable = $dir/run.sh"
	echo "transfer_executable = false"
	echo "initialdir = $dir"
	echo "output = job.out"
	echo "error = $dir/job.err"
	echo "log = job.log"
	echo "+IriJob = true"
	printf '%s\n' "$extra"
	echo "queue"
} > job.sub
src=$(condor_ce_submit job.sub | sed -n 's/.* submitted to cluster \([0-9]*\)\./\1/p')
echo "DIR=$dir"
echo "SRC=$src.0"
[ -n "$src" ] || exit 1

routed_id() { condor_ce_q -const "RoutedFromJobId == \"$src.0\"" -af ClusterId 2>/dev/null; condor_ce_history -const "RoutedFromJobId == \"$src.0\"" -af ClusterId 2>/dev/null; }
finished_or_held() {
	local st
	st=$(condor_ce_q "$src.0" -af JobStatus)
	[ -z "$st" ] && return 0
	[ "$st" = 5 ] && return 0
	condor_ce_q -const "RoutedFromJobId == \"$src.0\" && JobStatus == 5" -af ClusterId | grep -q .
}
wait_for "$timeout" finished_or_held || echo "TIMEOUT=1"

rid=$(routed_id | head -1)
echo "ROUTED=${rid:+$rid.0}"
held=$(condor_ce_q -const "(ClusterId == $src || RoutedFromJobId == \"$src.0\") && JobStatus == 5" -af HoldReason)
if [ -n "$held" ]; then
	echo "HOLD=$held"
	gid=$(condor_ce_q "$rid" -af GridJobId)
	condor_ce_rm "$src" >/dev/null 2>&1
else
	# The routed job reaches history after the source job; wait for it.
	wait_for 60 sh -c "condor_ce_history -const 'RoutedFromJobId == \"$src.0\"' -af ClusterId | grep -q ." || echo "ROUTED_HISTORY_TIMEOUT=1"
	echo "SRC_AD=$(condor_ce_history "$src.0" -limit 1 -af JobStatus ExitCode RoutedToJobId JobUniverse Owner IriJob)"
	echo "ROUTED_AD=$(condor_ce_history -const "RoutedFromJobId == \"$src.0\"" -limit 1 -af JobStatus ExitCode JobUniverse Owner IriJob GridResource)"
	gid=$(condor_ce_history -const "RoutedFromJobId == \"$src.0\"" -limit 1 -af GridJobId)
fi
echo "GRIDJOBID=$gid"
# GridJobId: "batch slurm <sandbox id> slurm/<date>/<batch id>"
sandbox=$(awk '{print $3}' <<<"$gid")
bid=$(awk '{print $4}' <<<"$gid"); bid=${bid##*/}
echo "BATCHID=$bid"
dbg=$(grep -l -F -- "$sandbox" /home/blahp-debug/*/submit.script 2>/dev/null | head -1)
echo "SAVED=${dbg%/submit.script}"
[ -n "$dbg" ] && sed -n 's/^#SBATCH /SBATCH=/p' "$dbg"
[ -n "$bid" ] && sacct -n -X -P -j "$bid" -o User,Account,Partition,NNodes,NCPUS,ReqMem,TimelimitRaw,AllocTRES,State | sed 's/^/SACCT=/'
[ -n "$bid" ] && sacct -n -X -P -j "$bid" -o NodeList | sed 's/^/NODES=/'
for f in out err; do
	if [ -e "job.$f" ]; then echo "FILE_$f=$(stat -c '%U %s' "job.$f") $(head -1 "job.$f")"; else echo "FILE_$f=missing"; fi
done
[ -e rel.txt ] && echo "REL=present" || echo "REL=missing"
true
