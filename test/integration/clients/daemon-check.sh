#!/bin/bash
# The co-located server as an HTCondor daemon: condor_master marks it
# ready, its ad reaches the collector, condor_reconfig changes a live
# setting without a restart, a submit and a cancel are in its audit journal
# (hash chain verified, read over AUDIT_READ), and condor_restart,
# condor_off and condor_on -daemon IRI act on it.
#
#   daemon-check.sh AP-CONTAINER BASE-URL ALICE-TOKEN-FILE
#
# Needs htcondor-audit (golang-htcondor's cmd/htcondor-audit) at
# /opt/clients/htcondor-audit in the container.
set -euo pipefail
AP=$1 BASE_URL=$2 TOK=$(cat "$3")
AUDIT=/opt/clients/htcondor-audit
JOURNAL=/var/log/condor/iri/IriAuditLog
fail() { echo "daemon: FAIL: $*" >&2; exit 1; }
api() { curl -sf -H "Authorization: Bearer $TOK" -H 'Content-Type: application/json' "$@"; }
x() { docker exec "$AP" "$@"; }
poll() { # seconds description command...
	local secs=$1 what=$2
	shift 2
	local deadline=$((SECONDS + secs))
	until "$@" >/dev/null 2>&1; do
		((SECONDS < deadline)) || fail "timed out after ${secs}s: $what"
		sleep 1
	done
}
facility() { curl -sf "$BASE_URL/api/v2/facility" | jq -r .name; }
facility_is() { [[ $(facility) == "$1" ]]; }
readies() { x grep -c "Setting ready state 'Ready' for IRI" /var/log/condor/MasterLog || true; }
running() { x pgrep -x htcondor-iri; }

# Ready: condor_master saw DC_SET_READY.
(($(readies) >= 1)) || fail "condor_master never marked IRI ready"
echo "daemon: condor_master marked IRI ready"

# The daemon ad.
ad_present() { [[ -n $(x condor_status -any -const 'MyType == "IRI"' -af Name) ]]; }
poll 60 "the IRI ad in the collector" ad_present
ad=$(x condor_status -any -const 'MyType == "IRI"' -af Name IriBackend IriTopology IriScheddReachable MyAddress)
echo "daemon: ad $ad"
[[ $ad == "iri@"*" AP COLOCATED true <"*"sock=iri_"* ]] || fail "unexpected IRI ad: $ad"

# condor_reconfig applies a live setting; the process stays.
pid=$(running)
before=$(facility)
x bash -c 'echo "IRI_FACILITY_NAME = Reconfigured by daemon-check" > /etc/condor/config.d/80-daemon-check.conf'
x condor_reconfig >/dev/null
poll 30 "the reconfigured facility name" facility_is "Reconfigured by daemon-check"
[[ $(running) == "$pid" ]] || fail "condor_reconfig restarted the server"
x rm -f /etc/condor/config.d/80-daemon-check.conf
x condor_reconfig >/dev/null
poll 30 "the facility name back" facility_is "$before"
echo "daemon: condor_reconfig changed IRI_FACILITY_NAME live (pid $pid kept)"

# A submit and a cancel, in the audit journal.
rid=$(api "$BASE_URL/api/v2/compute/resources" | jq -r '.[0].id')
spec='{"name":"daemon-check","executable":"/bin/sleep","arguments":["600"],"directory":"/tmp","resources":{"node_count":1,"process_count":1},"attributes":{"duration":600}}'
job=$(api -X POST -d "$spec" "$BASE_URL/api/v2/compute/job/$rid" | jq -r '.id') || fail "submit refused"
[[ -n $job && $job != null ]] || fail "submit returned no job id"
api -o /dev/null -X DELETE "$BASE_URL/api/v2/compute/cancel/$rid/$job" || fail "cancel of $job refused"
addr=$(x head -1 /var/log/condor/.iri_address)
has() { # type: a record of it for $job by alice that succeeded
	local hits
	hits=$(grep -F "Type = \"$1\"" <<<"$recs" | grep -F "Subject = \"$job\"" | grep -F 'Actor = "alice"' | grep -cF 'Outcome = "success"' || true)
	((hits == 1))
}
# The journal is written in the background: read it until both are there.
recorded() {
	recs=$(x timeout 30 "$AUDIT" cat -remote "$addr" 2>/dev/null) && has app.iri.job.submit && has app.iri.job.cancel
}
poll 60 "app.iri.job.submit and app.iri.job.cancel for $job read over AUDIT_READ" recorded
recorded || fail "app.iri.job.submit and app.iri.job.cancel for $job not read over AUDIT_READ"
grep -qF 'Type = "app.iri.privileges.dropped"' <<<"$recs" || fail "no app.iri.privileges.dropped"
verify=$(x "$AUDIT" verify $JOURNAL | tail -1)
echo "daemon: verify: $verify"
[[ $verify == *" 0 breaks"* ]] || fail "the journal's hash chain is broken"
echo "daemon: submit and cancel of $job by alice in the journal, read over AUDIT_READ from $addr"

# Test tokens: turned on and off by condor_reconfig. A test token works
# for alice until its key is removed; one that maps to root is refused;
# turning IRI_TEST_TOKENS off drops the keys left.
TT=/etc/condor/config.d/81-daemon-check-test-tokens.conf
mint() { # project: prints the token; the key id goes to /tmp/daemon-check-tt.err
	x bash -c "htcondor-iri test-token -provider amsc -sub alice-amsc-sub -claim amsc_project_context=$1 2>/tmp/daemon-check-tt.err"
}
kid_of() { x grep -o 'iri-test-[A-Za-z0-9_-]*' /tmp/daemon-check-tt.err | head -1; }
whoami_code() { curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $1" "$BASE_URL/api/v2/account/whoami"; }
x bash -c "echo 'IRI_TEST_TOKENS = true' > $TT"
x condor_reconfig >/dev/null
minted() { ttok=$(mint interactive) && [[ -n $ttok ]]; }
poll 30 "a test token minted after condor_reconfig" minted
kid=$(kid_of)
body=$(curl -sf -H "Authorization: Bearer $ttok" "$BASE_URL/api/v2/account/whoami") || fail "the test token does not work"
[[ $body == *alice* ]] || fail "the test token does not act as alice: $body"
x htcondor-iri test-token -provider amsc -remove "$kid" >/dev/null 2>&1 || fail "test-token -remove $kid failed"
[[ $(whoami_code "$ttok") == 401 ]] || fail "the test token still works after -remove"
echo "daemon: test token $kid worked for alice, refused after -remove"
if [[ -n ${IRI_SLOT_DIR:-} && -f $IRI_SLOT_DIR/etc/amsc_projects.json ]]; then
	map=$IRI_SLOT_DIR/etc/amsc_projects.json
	cp "$map" "$map.daemon-check"
	jq '.project_mapping["daemon-check-root"] = {"local_user": "root"}' "$map.daemon-check" >"$map"
	rtok=$(mint daemon-check-root) || fail "no test token for the root project"
	rkid=$(kid_of)
	code=$(whoami_code "$rtok")
	mv "$map.daemon-check" "$map"
	x htcondor-iri test-token -provider amsc -remove "$rkid" >/dev/null 2>&1 || true
	[[ $code == 401 ]] || fail "a test token mapped to root answered $code"
	echo "daemon: a test token mapped to root is refused"
fi
ttok=$(mint interactive) || fail "no second test token"
[[ $(whoami_code "$ttok") == 200 ]] || fail "the second test token does not work"
x rm -f "$TT"
x condor_reconfig >/dev/null
dropped() { [[ $(whoami_code "$ttok") == 401 ]]; }
poll 30 "the test key dropped once IRI_TEST_TOKENS is off" dropped
echo "daemon: IRI_TEST_TOKENS off by condor_reconfig dropped the key left"
testkeys() {
	local n
	recs=$(x timeout 30 "$AUDIT" cat -remote "$addr" 2>/dev/null) || return 1
	n=$(grep -F 'Type = "app.iri.testkey"' <<<"$recs" | grep -cF 'Action = "remove"' || true)
	((n >= 1))
}
poll 30 "app.iri.testkey records" testkeys
echo "daemon: test-key installs and removals are in the journal"

# condor_restart -daemon IRI: a new process, marked ready again.
n=$(readies)
x condor_restart -daemon IRI >/dev/null
restarted() { [[ $(readies) -gt $n && -n $(running) && $(running) != "$pid" ]] && facility_is "$before"; }
poll 90 "IRI restarted and ready" restarted
echo "daemon: condor_restart -daemon IRI: pid $pid -> $(running)"

# condor_off -daemon IRI: it stops and stays stopped; condor_on starts it.
pid=$(running)
x condor_off -daemon IRI >/dev/null
stopped() { ! x pgrep -x htcondor-iri; }
poll 60 "IRI stopped" stopped
exit_line=$(x grep -n "The IRI (pid $pid) exited" /var/log/condor/MasterLog | tail -1 | cut -d: -f1)
[[ -n $exit_line ]] || fail "MasterLog does not record pid $pid exiting"
if x tail -n +"$exit_line" /var/log/condor/MasterLog | grep -q 'restarting /usr/sbin/htcondor-iri'; then
	fail "condor_master restarts IRI after condor_off"
fi
n=$(readies)
x condor_on -daemon IRI >/dev/null
back() { [[ $(readies) -gt $n && -n $(running) ]] && facility_is "$before"; }
poll 90 "IRI back after condor_on" back
echo "daemon: condor_off -daemon IRI stopped pid $pid; condor_on started $(running)"
echo "daemon: PASS"
