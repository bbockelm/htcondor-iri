# Shared helpers for the CE first tests. Sourced by run.sh.
#
# Every check prints one JSON line on stdout:
#   {"test":"a","check":"...","result":"PASS|FAIL|INFO","detail":"..."}
# INFO lines record observations that answer a question rather than assert.

FT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ENV_DIR=$(cd "$FT_DIR/../../env" && pwd)
FT_PASS=0
FT_FAIL=0
FT_INFO=0
FT_CHECKS=0

# emit TEST CHECK RESULT DETAIL
emit() {
	jq -cn --arg t "$1" --arg c "$2" --arg r "$3" --arg d "$4" \
		'{test:$t, check:$c, result:$r, detail:$d}'
	case "$3" in
	PASS) FT_PASS=$((FT_PASS + 1)) ;;
	FAIL) FT_FAIL=$((FT_FAIL + 1)) ;;
	INFO) FT_INFO=$((FT_INFO + 1)) ;;
	esac
	[ "$3" = INFO ] || FT_CHECKS=$((FT_CHECKS + 1))
}

# check TEST CHECK DETAIL -- command...   PASS when the command succeeds.
check() {
	local t=$1 c=$2 d=$3
	shift 4
	if "$@" >/dev/null 2>&1; then emit "$t" "$c" PASS "$d"; else emit "$t" "$c" FAIL "$d"; fi
}

# expect_eq TEST CHECK WANT GOT
expect_eq() {
	if [ "$3" = "$4" ]; then emit "$1" "$2" PASS "got: $4"; else emit "$1" "$2" FAIL "want: $3; got: $4"; fi
}

# expect_match TEST CHECK REGEX TEXT   (grep -E on TEXT)
expect_match() {
	if printf '%s\n' "$4" | grep -Eq -- "$3"; then
		emit "$1" "$2" PASS "matched /$3/"
	else
		emit "$1" "$2" FAIL "no match for /$3/ in: $(printf '%s' "$4" | head -c 600)"
	fi
}

# expect_nomatch TEST CHECK REGEX TEXT
expect_nomatch() {
	if printf '%s\n' "$4" | grep -Eq -- "$3"; then
		emit "$1" "$2" FAIL "unexpected match for /$3/ in: $(printf '%s' "$4" | head -c 600)"
	else
		emit "$1" "$2" PASS "no /$3/"
	fi
}

# cx ENV USER -- run a bash script (stdin) in ENV's ce container as USER.
# Extra args become $1.. of the script.
cx() {
	local env=$1 user=$2
	shift 2
	docker compose -f "$ENV_DIR/$env/compose.yaml" exec -T -u "$user" ce bash -s -- "$@"
}

# The in-container helpers every script gets: wait_for (poll a condition
# with a deadline) and wait_log (block on a job's user log).
CX_PRELUDE='
set -uo pipefail
export PATH=/usr/bin:/usr/sbin:/bin:/sbin
# wait_for SECONDS cmd...: poll cmd once a second until it succeeds.
wait_for() { local d=$((SECONDS + $1)); shift; until "$@"; do (( SECONDS < d )) || return 1; sleep 1; done; }
# wait_log SECONDS LOG: block until every job in LOG has terminated.
wait_log() { condor_wait -wait "$1" "$2" >/dev/null; }
'
