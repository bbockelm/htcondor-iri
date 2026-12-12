# Submit one CE source job as the calling user (locally, FS auth) in
# $HOME/ft/NAME and print its id. The job runs run.sh, which records who and
# where it ran.
#   args: NAME UNIVERSE SUBMIT-LINES
name=$1 universe=$2 extra=$3
dir=$HOME/ft/$name
rm -rf "$dir" && mkdir -p "$dir" && cd "$dir" || exit 1
cat > run.sh <<'EOS'
#!/bin/sh
echo "OUT host=$(hostname -f) user=$(id -un)"
EOS
chmod +x run.sh
{
	echo "universe = $universe"
	echo "executable = $dir/run.sh"
	echo "transfer_executable = false"
	echo "initialdir = $dir"
	echo "output = job.out"
	echo "error = job.err"
	echo "log = job.log"
	printf '%s\n' "$extra"
	echo "queue"
} > job.sub
src=$(condor_ce_submit job.sub 2>/dev/null | sed -n 's/.* submitted to cluster \([0-9]*\)\./\1/p')
echo "DIR=$dir"
echo "SRC=$src"
