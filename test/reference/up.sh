#!/usr/bin/env bash
# Start the reference implementation + demo adapter + local issuer, wait until
# healthy, and write the connection settings to $HCACHE/reference.env:
#   IRI_BASE_URL, IRI_TOKEN (an issuer-minted Keycard JWT), IRI_ISSUER_URL.
# Ports: IRI_REF_PORT (18080), IRI_ISSUER_PORT (18081), loopback only.
. "$(dirname "$0")/../lib/common.sh"

export IRI_REF_SRC IRI_DEMO_SRC IRI_REF_IMAGE_TAG
IRI_REF_SRC=$(fetch_src iri-facility-api-python "$IRI_REF_REPO" "$IRI_REF_COMMIT")
IRI_DEMO_SRC=$(fetch_src iri-facility-api-demo-adapter "$IRI_DEMO_REPO" "$IRI_DEMO_COMMIT")
IRI_REF_IMAGE_TAG="${IRI_REF_COMMIT:0:12}-${IRI_DEMO_COMMIT:0:12}"
export IRI_REF_PORT="${IRI_REF_PORT:-18080}" IRI_ISSUER_PORT="${IRI_ISSUER_PORT:-18081}"

cd "$HARNESS_DIR/reference"
docker compose up -d --build --wait --wait-timeout 120 >&2

base="http://localhost:$IRI_REF_PORT"
issuer="http://localhost:$IRI_ISSUER_PORT"
token=$(curl -fsS "$issuer/token?sub=iri-harness-user&amsc_project_context=interactive&lifetime=14400")
# Prove the token is accepted through the AmSC path, not just the demo key.
who=$(curl -fsS -H "Authorization: Bearer $token" "$base/api/v2/account/whoami") || die "reference refused the issuer's token"
log "whoami with issuer token: $who"

cat >"$HCACHE/reference.env" <<ENV
IRI_BASE_URL=$base
IRI_TOKEN=$token
IRI_ISSUER_URL=$issuer
ENV
log "reference up: $base (settings in $HCACHE/reference.env)"
