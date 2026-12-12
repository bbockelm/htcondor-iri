#!/usr/bin/env bash
# Smoke tests of the container images (packaging/images), run by CI on each
# pull request against images it builds without pushing.
#
#   test/images/run.sh server IMAGE   e.g. ghcr.io/bbockelm/htcondor-iri:dev
#   test/images/run.sh demo IMAGE     e.g. ghcr.io/bbockelm/htcondor-iri-demo:dev
#
# server: the image runs as a non-root uid; `config check` refuses the image's
#   default configuration without a TLS key pair; with a minimal off-host
#   configuration mounted in config.d as Kubernetes mounts a ConfigMap, a read-only root filesystem and a state
#   volume, the server answers /api/v2/openapi.json, creates its signing key and
#   issuer keystore on the volume, and publishes the same issuer keys after a
#   restart.
# demo: the image holds no key material; a container started with
#   `docker run -p` serves the web interface, its login page and the API, gives
#   tokens through the password grant and `demo token`, and has seeded jobs; a
#   second container from the same image has its own password, provider key,
#   pool signing key and JWKS; a restart keeps the first container's keys and
#   jobs; `docker stop` stops it cleanly. With IRI_IMAGES_BROWSER=1 it also
#   runs the demo's Playwright login test (web/e2e/demo.spec.ts) in Chromium.
#
# Environment:
#   OUT         where the containers' logs go (default .cache/images/<kind>)
#   DEMO_PORT   the host port of the demo (default 8743); the container
#               listens on the same port, as the demo's URLs name it
#   READY_TIMEOUT  seconds to wait for the demo (default 300)
#
# Nothing here prints a password, key or token.
set -euo pipefail

kind=${1:?usage: $0 server|demo IMAGE}
image=${2:?usage: $0 server|demo IMAGE}
root=$(cd "$(dirname "$0")/../.." && pwd)
out=${OUT:-$root/.cache/images/$kind}
prefix=iri-images-$kind-$$
mkdir -p "$out"

checks=0
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { checks=$((checks + 1)); echo "ok $checks - $*"; }
check() { # description command...
	local what=$1
	shift
	if "$@"; then ok "$what"; else fail "$what"; fi
}

containers=()
volumes=()
work=$(mktemp -d)
cleanup() {
	local c
	for c in "${containers[@]+"${containers[@]}"}"; do
		logs "$c" >"$out/$c.log" || true
		docker rm -f "$c" >/dev/null 2>&1 || true
	done
	for c in "${volumes[@]+"${volumes[@]}"}"; do
		docker volume rm -f "$c" >/dev/null 2>&1 || true
	done
	rm -rf "$work"
}
trap cleanup EXIT

# logs CONTAINER: its output, without the demo password its banner prints.
logs() {
	docker logs "$1" 2>&1 | sed -E 's/(password: |password=)[^ ]+/\1<redacted>/g'
}

# poll SECONDS COMMAND...: run COMMAND until it succeeds or SECONDS pass.
poll() {
	local secs=$1
	shift
	local deadline=$((SECONDS + secs))
	until "$@" >/dev/null 2>&1; do
		((SECONDS < deadline)) || return 1
		sleep 1
	done
}

inspect() { docker image inspect "$image" --format "$1"; }

# jqt FILTER FILE: jq -e, quietly.
jqt() { jq -e "$1" "$2" >/dev/null; }

# --- server -----------------------------------------------------------------

test_server() {
	check "the image runs as uid 65532, not root" test "$(inspect '{{.Config.User}}')" = 65532:65532
	check "it exposes 8443" test "$(inspect '{{json .Config.ExposedPorts}}')" = '{"8443/tcp":{}}'
	check "CONDOR_CONFIG names the image's configuration" \
		grep -qx 'CONDOR_CONFIG=/etc/htcondor-iri/condor_config' <<<"$(inspect '{{range .Config.Env}}{{println .}}{{end}}')"
	check "OCI labels: source and license" test \
		"$(inspect '{{index .Config.Labels "org.opencontainers.image.source"}} {{index .Config.Labels "org.opencontainers.image.licenses"}}')" = \
		"https://github.com/bbockelm/htcondor-iri Apache-2.0"
	local v
	v=$(docker run --rm "$image" version)
	check "the binary runs: $v" grep -q '^htcondor-iri ' <<<"$v"

	# A minimal off-host configuration, laid out as Kubernetes mounts a
	# ConfigMap: each file a symbolic link into a hidden directory.
	local data=$work/config.d/..2026_01_01_00_00_00.000
	mkdir -p "$data"
	ln -s "$(basename "$data")" "$work/config.d/..data"
	ln -s ..data/90-test.conf "$work/config.d/90-test.conf"
	cat >"$data/90-test.conf" <<-'EOF'
		COLLECTOR_HOST = 127.0.0.1:9618
		IRI_SCHEDD_NAME = ap.example.org
		IRI_PUBLIC_URL = https://iri.example.org
		IRI_FACILITY_NAME = Example Facility
		IRI_FACILITY_SHORT_NAME = example
	EOF
	chmod -R a+rX "$work/config.d"
	docker run --rm -v "$work/config.d:/etc/htcondor-iri/config.d:ro" "$image" config check >"$work/check.txt" 2>&1 && fail "config check accepted the default configuration without a TLS key pair"
	check "config check refuses the default configuration for its missing TLS key pair" grep -q 'tls.crt' "$work/check.txt"
	cat >"$data/91-plain-http.conf" <<-'EOF'
		IRI_TLS_CERTIFICATE_FILE =
		IRI_TLS_KEY_FILE =
	EOF
	chmod a+r "$data/91-plain-http.conf"
	ln -s ..data/91-plain-http.conf "$work/config.d/91-plain-http.conf"
	# shellcheck disable=SC2016 # expands in bash -c
	check "config check accepts the minimal configuration" \
		bash -c 'docker run --rm -v "$1:/etc/htcondor-iri/config.d:ro" "$2" config check >"$3" 2>&1' _ "$work/config.d" "$image" "$out/config-check.txt"

	local vol=$prefix-state c=$prefix
	volumes+=("$vol")
	containers+=("$c")
	docker run -d --name "$c" --read-only --tmpfs /tmp -p 127.0.0.1::8443 \
		-v "$work/config.d:/etc/htcondor-iri/config.d:ro" -v "$vol:/var/lib/htcondor-iri" "$image" >/dev/null
	local port url
	port=$(docker port "$c" 8443/tcp | head -1 | sed 's/.*://')
	url=http://127.0.0.1:$port
	check "the server answers /api/v2/openapi.json" poll 60 curl -fsS -o "$work/openapi.json" "$url/api/v2/openapi.json"
	check "openapi.json is an OpenAPI document" jqt '.openapi and .paths' "$work/openapi.json"
	check "its first start created the signing key on the state volume" docker cp "$c:/var/lib/htcondor-iri/passwords.d/POOL" "$work/POOL"
	check "and the issuer keystore" docker cp "$c:/var/lib/htcondor-iri/issuer.json" "$work/issuer.json"
	rm -f "$work/POOL" "$work/issuer.json"
	curl -fsS "$url/issuer/jwks" | jq -cS '[.keys[].kid] | sort' >"$work/jwks1"
	check "the issuer publishes keys" jqt 'length >= 1' "$work/jwks1"

	docker restart "$c" >/dev/null
	port=$(docker port "$c" 8443/tcp | head -1 | sed 's/.*://')
	url=http://127.0.0.1:$port
	check "the server answers after a restart" poll 60 curl -fsS -o /dev/null "$url/api/v2/openapi.json"
	curl -fsS "$url/issuer/jwks" | jq -cS '[.keys[].kid] | sort' >"$work/jwks2"
	check "it publishes the same issuer keys after the restart" cmp -s "$work/jwks1" "$work/jwks2"

	expect_checks 14
}

# --- demo -------------------------------------------------------------------

dir=/var/lib/htcondor-iri-demo

# demo_ready CONTAINER: the demo printed its banner.
demo_ready() {
	docker logs "$1" 2>&1 | grep -q 'Stop with Ctrl-C.'
}

# wait_demo CONTAINER
wait_demo() {
	local c=$1
	if ! poll "${READY_TIMEOUT:-300}" demo_ready "$c"; then
		logs "$c" | tail -60 >&2
		fail "$c was not ready in ${READY_TIMEOUT:-300}s"
	fi
}

# secret_hashes CONTAINER: the sha256 of each file holding a secret.
secret_hashes() {
	docker exec "$1" sh -c "cd $dir && sha256sum idp/password idp/key.json passwords.d/POOL" | awk '{print $1}'
}

# jwks CONTAINER: the demo provider's published key ids.
jwks() {
	local port
	port=$(docker exec "$1" sh -c "jq -r .port $dir/demo.json 2>/dev/null || sed -n 's/.*\"port\": *\\([0-9]*\\).*/\\1/p' $dir/demo.json")
	docker exec "$1" curl -fsS "http://localhost:$port/idp/jwks" | jq -cS '[.keys[] | .kid + " " + (.n // .x // "")] | sort'
}

# token CONTAINER USER: an access token from the password grant, from the host.
token() {
	local pw
	pw=$(docker exec "$1" cat "$dir/idp/password")
	curl -fsS -d grant_type=password -d client_id=htcondor-iri-cli -d username="$2" --data-urlencode "password=$pw" \
		"$base/idp/token" | jq -r .access_token
}

# api USER-TOKEN METHOD PATH [BODY]
api() {
	local tok=$1 method=$2 path=$3 body=${4-}
	if [[ -n $body ]]; then
		curl -fsS -X "$method" -H "Authorization: Bearer $tok" -H 'Content-Type: application/json' -d "$body" "$base/api/v2$path"
	else
		curl -fsS -X "$method" -H "Authorization: Bearer $tok" "$base/api/v2$path"
	fi
}

# jobs TOKEN: the ids of the user's jobs, current and historical, sorted.
jobs() {
	local tok=$1 rid
	rid=$(api "$tok" GET /compute/resources | jq -r '.[0].id')
	{
		api "$tok" POST "/compute/status/$rid" '{}'
		api "$tok" POST "/compute/status/$rid?historical=true" '{}'
	} | jq -r '.[].id' | sort -u
}

# seeded TOKEN FILE: the user has at least the 3 seeded jobs; their ids go
# in FILE.
seeded() {
	jobs "$1" >"$2" && (($(wc -l <"$2") >= 3))
}

# kept TOKEN FILE: every job id in FILE is still the user's.
kept() {
	jobs "$1" >"$2.now" && test -z "$(comm -23 "$2" "$2.now")"
}

test_demo() {
	local port=${DEMO_PORT:-8743}
	base=http://localhost:$port
	check "the image runs as uid 10001, not root" test "$(inspect '{{.Config.User}}')" = 10001:10001
	check "it exposes 8743" test "$(inspect '{{json .Config.ExposedPorts}}')" = '{"8743/tcp":{}}'
	check "its state directory is empty: no key or password in the image" \
		test -z "$(docker run --rm --entrypoint find "$image" "$dir" -mindepth 1)"
	check "the image holds no HTCondor signing key or token" \
		test -z "$(docker run --rm --user 0 --entrypoint find "$image" /etc/condor/passwords.d /etc/condor/tokens.d -mindepth 1)"

	local a=$prefix-a b=$prefix-b
	volumes+=("$a" "$b")
	containers+=("$a" "$b")
	# The demo's URLs name the port it listens on, so both sides of -p match.
	docker run -d --name "$a" -p "127.0.0.1:$port:$port" -v "$a:$dir" "$image" -seed -port "$port" >/dev/null
	docker run -d --name "$b" -v "$b:$dir" "$image" -seed >/dev/null
	wait_demo "$a"
	check "the demo seeded jobs and tasks" grep -q 'Seeded 3 jobs and 3 tasks for each of 2 users' <<<"$(docker logs "$a" 2>&1)"
	check "the web interface answers through the published port" \
		bash -c "curl -fsS '$base/' | grep -qi '<html'"
	check "the API answers through the published port" curl -fsS -o /dev/null "$base/api/v2/openapi.json"
	local login
	login=$(curl -fsS -o /dev/null -w '%{redirect_url}' "$base/login")
	check "/login sends the browser to the demo's provider" grep -q "^$base/idp/authorize?" <<<"$login"
	check "the provider's sign-in page has the password field" \
		bash -c "curl -fsS '$login' | grep -q 'id=\"password\"'"

	local alice bob
	alice=$(token "$a" alice)
	check "the password grant gives alice a token" test -n "$alice" -a "$alice" != null
	check "whoami with it is alice" test "$(api "$alice" GET /account/whoami | jq -r .username)" = alice
	bob=$(docker exec "$a" htcondor-iri demo token -dir "$dir" -user bob)
	check "demo token in the container gives bob a token" test "$(api "$bob" GET /account/whoami | jq -r .username)" = bob
	check "alice sees her seeded jobs" poll 120 seeded "$alice" "$work/alice.jobs"

	if [[ ${IRI_IMAGES_BROWSER:-} == 1 ]]; then
		local pw
		pw=$(docker exec "$a" cat "$dir/idp/password")
		# shellcheck disable=SC2016 # expands in bash -c
		check "the Playwright demo login test passes in Chromium" \
			bash -c 'cd "$1/web" && BASE_URL="$2" DEMO_PASSWORD="$3" DEMO_USER=bob DEMO_ADMIN=alice PLAYWRIGHT_BROWSERS=chromium \
				npx playwright test e2e/demo.spec.ts --reporter=line >"$4/playwright.txt" 2>&1 &&
				grep -Eq "^ *[1-9][0-9]* passed" "$4/playwright.txt" &&
				! grep -Eq "[0-9]+ (failed|flaky|skipped|did not run)" "$4/playwright.txt"' \
			_ "$root" "$base" "$pw" "$out"
	fi

	wait_demo "$b"
	secret_hashes "$a" >"$work/a.secrets"
	secret_hashes "$b" >"$work/b.secrets"
	check "each container has a password, a provider key and a pool signing key" \
		test "$(wc -l <"$work/a.secrets")" -eq 3 -a "$(wc -l <"$work/b.secrets")" -eq 3
	check "two containers from the same image share none of them" \
		test -z "$(sort "$work/a.secrets" "$work/b.secrets" | uniq -d)"
	jwks "$a" >"$work/a.jwks"
	jwks "$b" >"$work/b.jwks"
	check "the two providers publish different keys" \
		bash -c "jq -e 'length >= 1' '$work/a.jwks' >/dev/null && ! cmp -s '$work/a.jwks' '$work/b.jwks'"
	docker rm -f "$b" >/dev/null

	local t0=$SECONDS
	docker stop -t 120 "$a" >/dev/null
	check "docker stop stopped the demo in $((SECONDS - t0))s, exit status 0" \
		test "$(docker inspect "$a" --format '{{.State.ExitCode}}')" = 0
	logs "$a" >"$out/$a-first.log"
	docker start "$a" >/dev/null
	poll 300 bash -c "docker logs '$a' 2>&1 | grep -c 'Stop with Ctrl-C.' | grep -qx 2" ||
		fail "the restarted demo was not ready"
	ok "the demo restarts on its volume"
	check "the restart keeps the keys and the password" cmp -s "$work/a.secrets" <(secret_hashes "$a")
	alice=$(token "$a" alice)
	check "alice's jobs survive the restart" poll 60 kept "$alice" "$work/alice.jobs"

	if [[ ${IRI_IMAGES_BROWSER:-} == 1 ]]; then
		expect_checks 21
	else
		expect_checks 20
	fi
}

expect_checks() {
	((checks == $1)) || fail "made $checks checks, want $1"
	echo "$kind image: $checks checks passed"
}

case $kind in
server) test_server ;;
demo) test_demo ;;
*) fail "unknown kind $kind (server or demo)" ;;
esac
