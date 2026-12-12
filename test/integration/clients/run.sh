#!/bin/bash
# Every real-client and contract runner (test/run_all.sh) against htcondor-iri
# deployed the way an admin would co-locate it: started by the AP's
# condor_master (IRI in DAEMON_LIST), AmSC-Keycard-shaped tokens from
# iri-test-issuer with its DNSBL as the revocation list, project
# "interactive" mapped to alice. Then the differential against a reference
# baseline (test/reference), when one exists.
#
#   test/integration/clients/run.sh          set up, run everything, tear down (KEEP=1 keeps it up)
#   test/integration/clients/run.sh up       set up only (prints BASE_URL; tokens in $out/tokens)
#   test/integration/clients/run.sh down     tear down
#
# Runs its own copy of test/env/ap (compose project iri-clients, container
# iri-clients-ap, network iri-clients). The server is published on
# 127.0.0.1:$IRI_CLIENTS_PORT (18543), which is also its IRI_PUBLIC_URL.
# Knobs: iri.conf beside this script. Output: $out/run_all (run_all.sh's
# OUT_DIR). Reference baseline: $IRI_REFERENCE_OUT (default
# .cache/harness/baseline-reference, a run_all.sh output against
# test/reference/up.sh); the differential is skipped, and says so, without it.
#
# Per-runner settings (see test/run_all.sh): IRI_SCHEMATHESIS_MAX_EXAMPLES
# defaults to 10 here (the seeded pass submits real jobs and tasks).
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
envdir="$root/test/env/ap"
out="$root/.cache/integration/clients"
export COMPOSE_PROJECT_NAME=${COMPOSE_PROJECT_NAME:-iri-clients}
export IRI_CLIENTS_CONTAINER=${IRI_CLIENTS_CONTAINER:-iri-clients-ap}
export IRI_CLIENTS_NETWORK=${IRI_CLIENTS_NETWORK:-iri-clients}
export IRI_CLIENTS_PORT=${IRI_CLIENTS_PORT:-18543}
export IRI_SLOT_DIR="$out/slot"
export CLIENTS_BIN_DIR="$out/bin"
export FIRSTTESTS_BIN_DIR="$out/firsttests"
AP=$IRI_CLIENTS_CONTAINER
BASE_URL=http://127.0.0.1:$IRI_CLIENTS_PORT
ISS=http://127.0.0.1:8900
AUD=https://iri.test

compose() { docker compose -f "$envdir/compose.yaml" -f "$here/compose.clients.yaml" "$@"; }

# Poll a command until it succeeds or the deadline passes.
poll() { # seconds description command...
	local secs=$1 what=$2
	shift 2
	local deadline=$((SECONDS + secs))
	until "$@" >/dev/null 2>&1; do
		if ((SECONDS >= deadline)); then
			echo "timed out after ${secs}s: $what" >&2
			return 1
		fi
		sleep 1
	done
}

down() { compose down -v --remove-orphans; }

up() {
	mkdir -p "$out" "$IRI_SLOT_DIR/config.d" "$IRI_SLOT_DIR/etc" "$CLIENTS_BIN_DIR" "$FIRSTTESTS_BIN_DIR"
	goarch=${IRI_TEST_GOARCH:-$(docker version -f '{{.Server.Arch}}')}  # the Docker host's, as GOARCH
	echo "== building htcondor-iri, iri-test-issuer and htcondor-audit (linux/$goarch)"
	export PATH="$HOME/sdk/go1.26.8/bin:$PATH"
	(cd "$root" && GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$IRI_SLOT_DIR/htcondor-iri" ./cmd/htcondor-iri &&
		GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$CLIENTS_BIN_DIR/iri-test-issuer" ./cmd/iri-test-issuer &&
		GOOS=linux GOARCH=$goarch CGO_ENABLED=0 go build -o "$CLIENTS_BIN_DIR/htcondor-audit" github.com/htcondor/golang-htcondor/cmd/htcondor-audit)
	{
		cat "$here/iri.conf"
		echo "IRI_PUBLIC_URL = $BASE_URL"
	} >"$IRI_SLOT_DIR/config.d/clients.conf"
	cp "$here/amsc_projects.json" "$IRI_SLOT_DIR/etc/amsc_projects.json"

	if ! docker image inspect "${IRI_AP_IMAGE:-iri-ap:dev}" >/dev/null 2>&1; then
		"$envdir/env.sh" build
	fi
	echo "== starting $AP (IRI_ENABLE: condor_master starts htcondor-iri)"
	compose up -d --no-build ap
	poll 180 "AP ready" docker exec "$AP" bash -c '
		test -s /etc/condor/passwords.d/POOL &&
		[[ -n "$(condor_status -schedd -af Name)" && -n "$(condor_status -af Name)" ]] &&
		[[ -n "$(condor_status -any -const "MyType == \"HTCondorDB\"" -af Name)" ]]'
	docker exec "$AP" pgrep -x htcondor-iri >/dev/null || {
		echo "condor_master did not start htcondor-iri" >&2
		docker exec "$AP" grep -i iri /var/log/condor/MasterLog >&2
		return 1
	}

	echo "== iri-test-issuer with its DNSBL (zone revoked.test)"
	docker exec -u 0 "$AP" install -d -m 0700 /root/iri-tokens
	docker exec -d -u 0 "$AP" bash -c "exec /opt/clients/iri-test-issuer serve -listen 127.0.0.1:8900 \
		-keys /root/iri-tokens/keys.json -dns-listen 127.0.0.1:8953 -zone revoked.test > /tmp/iri-issuer.log 2>&1"
	poll 30 "issuer" docker exec "$AP" curl -sf $ISS/.well-known/openid-configuration
	poll 60 "htcondor-iri" curl -sf "$BASE_URL/api/v2/facility"

	mkdir -p "$out/tokens"
	chmod 700 "$out/tokens"
	mint() { # file sub project [jti]
		docker exec -u 0 "$AP" /opt/clients/iri-test-issuer mint -keys /root/iri-tokens/keys.json \
			-iss $ISS -aud $AUD -sub "$2" -project "$3" ${4:+-jti "$4"} -ttl 12h >"$out/tokens/$1"
	}
	mint alice alice-amsc-sub interactive
	mint revoked alice-amsc-sub interactive "revoked-$(date +%s)"

	# Auth checks: the DNSBL is consulted (REVOCATION_FAIL_OPEN = false).
	code() { curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $(cat "$out/tokens/$1")" "$BASE_URL/api/v2/account/projects"; }
	[[ $(code alice) == 200 ]] || { echo "alice's token refused" >&2; return 1; }
	jti=$(python3 -c 'import base64,json,sys; p=sys.argv[1].split(".")[1]; print(json.loads(base64.urlsafe_b64decode(p+"=="))["jti"])' "$(cat "$out/tokens/revoked")")
	docker exec "$AP" curl -sf -o /dev/null -X POST -d "jti=$jti" $ISS/test/revoke
	[[ $(code revoked) == 401 ]] || { echo "a revoked token was accepted" >&2; return 1; }
	echo "auth: token accepted; revoked token refused (401)"

	"$here/privdrop-check.sh" "$AP" "$BASE_URL" "$out/tokens/alice"
	"$here/daemon-check.sh" "$AP" "$BASE_URL" "$out/tokens/alice"

	# One resolved incident, so getIncident and getEventByIncident have real ids.
	id=$(docker exec "$AP" htcondor-iri incident open -name "Harness seed incident" -resource pool)
	docker exec "$AP" htcondor-iri incident resolve "$id" >/dev/null
	echo "BASE_URL=$BASE_URL"
}

case "${1:-}" in
down)
	down
	exit 0
	;;
up)
	up
	exit 0
	;;
"") ;;
*)
	echo "usage: $0 [up|down]" >&2
	exit 2
	;;
esac

up
rc=0
export IRI_UNIMPLEMENTED=$root/test/contract/unimplemented.txt
export IRI_GENERATED_ARGS="--fs-dir /tmp --job-dir /tmp"
export IRI_SCHEMATHESIS_MAX_EXAMPLES=${IRI_SCHEMATHESIS_MAX_EXAMPLES:-10}
rm -rf "$out/run_all"
"$root/test/run_all.sh" "$BASE_URL" "$(cat "$out/tokens/alice")" "$out/run_all" || rc=$?
ref=${IRI_REFERENCE_OUT:-$root/.cache/harness/baseline-reference}
if [[ -d $ref ]]; then
	"$root/test/differential/run_differential.sh" "$out/run_all" "$ref" >"$out/run_all/differential.log" 2>&1 || rc=1
	grep -E '^\[diff' "$out/run_all/differential.log" | tail -20 || true
else
	echo "differential: SKIPPED (no reference baseline at $ref)"
fi
docker exec "$AP" cat /var/log/condor/iri/IriLog >"$out/run_all/IriLog" || true
docker exec "$AP" grep -i iri /var/log/condor/MasterLog >"$out/run_all/MasterLog.iri" || true
if [[ "${KEEP:-0}" != 1 ]]; then
	down >/dev/null 2>&1 || true
fi
exit "$rc"
