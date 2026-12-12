#!/usr/bin/env bash
# Stop and remove the reference containers and network. --purge also removes the image.
. "$(dirname "$0")/../lib/common.sh"
export IRI_REF_SRC=unused IRI_DEMO_SRC=unused IRI_REF_IMAGE_TAG="${IRI_REF_COMMIT:0:12}-${IRI_DEMO_COMMIT:0:12}"
cd "$HARNESS_DIR/reference"
if [ "${1:-}" = "--purge" ]; then
	docker compose down --volumes --rmi all >&2
else
	docker compose down --volumes >&2
fi
