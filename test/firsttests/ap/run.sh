#!/bin/bash
# Driver for the AP first tests against test/env/ap.
#
#   test/firsttests/ap/run.sh            all tests: a c d e f b
#   test/firsttests/ap/run.sh a c        selected tests (d needs a and c in the
#                                        same run; e needs a and c)
#
# Brings the environment up if it is not running. Results, one JSON object
# per line, go to .cache/firsttests/ap/results.jsonl (and stdout); program
# logs to .cache/firsttests/ap/*.log. Exits non-zero unless every expected
# result line is present and PASS.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
envdir="$root/test/env/ap"
out="$root/.cache/firsttests/ap"
bin_dir="$envdir/.build/firsttests"
# The containers; see test/env/ap/README.md (A second copy).
AP=${IRI_AP_CONTAINER:-iri-ap-ap}
REMOTE=${IRI_AP_REMOTE_CONTAINER:-iri-ap-remote}
BIN=/opt/firsttests/iri-ap-firsttest
LATENCY_N=${LATENCY_N:-100}
NORESCHED_N=${NORESCHED_N:-10}
NOINPUT_N=${NOINPUT_N:-20}

steps=("$@")
[[ ${#steps[@]} -eq 0 ]] && steps=(a c d e f b)
want() { local s; for s in "${steps[@]}"; do [[ $s == "$1" ]] && return 0; done; return 1; }

mkdir -p "$out" "$bin_dir"
: > "$out/results.jsonl"

goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}  # the Docker host's, as GOARCH
echo "== building iri-ap-firsttest (linux/$goarch)"
export PATH="$HOME/sdk/go1.26.8/bin:$PATH"
(cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$bin_dir/iri-ap-firsttest.new" ./test/firsttests/ap)
mv "$bin_dir/iri-ap-firsttest.new" "$bin_dir/iri-ap-firsttest"

if [[ "$(docker inspect -f '{{.State.Running}}' $AP 2>/dev/null)" != "true" ]]; then
    "$envdir/env.sh" up
else
    "$envdir/env.sh" wait
fi
# The bind mount can lag a fresh binary on Docker Desktop: wait for it to
# be the one just built (same size), with a deadline.
size=$(stat -c %s "$bin_dir/iri-ap-firsttest" 2>/dev/null || stat -f %z "$bin_dir/iri-ap-firsttest")
deadline=$((SECONDS + 30))
until [[ "$(docker exec $AP stat -c %s $BIN 2>/dev/null)" == "$size" ]]; do
    (( SECONDS < deadline )) || { echo "binary not visible in $AP" >&2; exit 1; }
    sleep 1
done

# run <log-name> <docker exec args...>: run one step, keep its RESULT lines.
run() {
    local name=$1; shift
    local rc=0
    docker exec "$@" >"$out/$name.out" 2>"$out/$name.log" || rc=$?
    grep '^RESULT ' "$out/$name.out" | sed 's/^RESULT //' | tee -a "$out/results.jsonl" || true
    if (( rc != 0 )); then
        echo "{\"test\":\"$name\",\"status\":\"FAIL\",\"summary\":\"step exited $rc\",\"details\":{\"log\":\"$out/$name.log\"}}" | tee -a "$out/results.jsonl"
    fi
}
field() { python3 -c 'import json,sys; t,k=sys.argv[1],sys.argv[2].split(".")
for l in open(sys.argv[3]):
    d=json.loads(l)
    if d["test"]==t:
        v=d
        for p in k: v=v[p]
        print(v); break' "$1" "$2" "$out/results.jsonl"; }

expected=()
echo "== mint"
run mint -u 0 $AP $BIN mint

if want a; then
    echo "== (a) task job via spool"
    key="iri-a-$(date +%s)-$RANDOM"
    mark=$(docker exec $AP $BIN logmark)
    run a -u htcondor-iri $AP $BIN task -test a -n 1 -key "$key" -wait-gone
    expected+=(a)
    if want d; then
        run d-a $AP $BIN logscan -test d-a -from "$mark" -want alice@iri-ap.test \
            -need QMGMT_WRITE_CMD,SPOOL_JOB_FILES_WITH_PERMS,RESCHEDULE,TRANSFER_DATA_WITH_PERMS
        expected+=(d-a)
    fi
fi

if want c; then
    echo "== (c) remote non-spooled submit"
    marker="iri-c-$(date +%s)-$RANDOM"
    docker exec -u alice $AP mkdir -p /home/alice/iri-c
    docker exec -u alice $AP rm -f /home/alice/iri-c/out.txt /home/alice/iri-c/err.txt /home/alice/iri-c/job.log
    docker exec $REMOTE mkdir -p /var/lib/htcondor-iri/tokens
    docker exec $AP cat /var/lib/htcondor-iri/tokens/alice.jwt |
        docker exec -i $REMOTE sh -c 'umask 077; cat > /var/lib/htcondor-iri/tokens/alice.jwt'
    mark=$(docker exec $AP $BIN logmark)
    run c $REMOTE $BIN remote -marker "$marker"
    run c-output $AP $BIN checkfile -path /home/alice/iri-c/out.txt -owner alice -marker "$marker"
    expected+=(c c-output)
    if want d; then
        run d-c $AP $BIN logscan -test d-c -from "$mark" -want alice@iri-ap.test -need QMGMT_WRITE_CMD
        expected+=(d-c)
    fi
fi

if want d; then
    echo "== (d) FS left in the client's methods"
    run d-fsfirst -u htcondor-iri $AP $BIN fsfirst
    expected+=(d-fsfirst)
fi

if want e; then
    echo "== (e) ScheddSync sanity"
    hist=""
    if want a; then
        hist="$(field a details.first_cluster):IriTask;IdempotencyKey=$(field a details.idempotency_key)"
    fi
    if want c; then
        hist="${hist:+$hist,}$(field c details.cluster):IriJob"
    fi
    run e -u htcondor-iri $AP $BIN mirror -history "$hist"
    expected+=(e)
fi

if want f; then
    echo "== (f) idempotency guard"
    run f -u htcondor-iri $AP $BIN idem
    expected+=(f)
fi

if want b; then
    echo "== (b) task latency: $LATENCY_N with reschedule, $NORESCHED_N without, $NOINPUT_N with nothing spooled"
    run b -u htcondor-iri $AP $BIN task -test b -n "$LATENCY_N" -cleanup edit
    run b-noresched -u htcondor-iri $AP $BIN task -test b-noresched -n "$NORESCHED_N" -no-reschedule -cleanup edit
    run b-noinput -u htcondor-iri $AP $BIN task -test b-noinput -n "$NOINPUT_N" -no-input -cleanup edit
    expected+=(b b-noresched b-noinput)
fi

echo "== summary"
python3 - "$out/results.jsonl" "${expected[@]}" <<'EOF'
import json, sys
path, expected = sys.argv[1], sys.argv[2:]
got = {}
for line in open(path):
    d = json.loads(line)
    if d["test"] != "mint":
        got.setdefault(d["test"], []).append(d["status"])
bad = 0
for t in expected:
    st = got.get(t)
    if st is None:
        print(f"{t:12} MISSING"); bad += 1
    else:
        s = "PASS" if all(x == "PASS" for x in st) else "FAIL"
        bad += s != "PASS"
        print(f"{t:12} {s}")
for t in got:
    if t not in expected:
        print(f"{t:12} {'/'.join(got[t])} (unexpected)"); bad += 1
for t in ("b", "b-noresched", "b-noinput"):
    for line in open(path):
        d = json.loads(line)
        if d["test"] == t and "total_ms" in d.get("details", {}):
            s = d["details"]["total_ms"]
            print(f"{t}: n={int(s['n'])} median={s['median']:.0f}ms p95={s['p95']:.0f}ms "
                  f"min={s['min']:.0f}ms max={s['max']:.0f}ms (2 s threshold: median {'under' if s['median'] < 2000 else 'OVER'})")
print(f"{len(expected)} expected results, {bad} not passing")
sys.exit(1 if bad or not expected else 0)
EOF
