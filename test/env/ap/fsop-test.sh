#!/bin/sh
# Stand-in for `htcondor-iri fsop <op>` in the first tests: reads the spooled
# request.json from the job's working directory and writes result.json next
# to it, recording who ran it and where.
set -eu
req=$(cat request.json)
printf '{"uid":%s,"user":"%s","cwd":"%s","request":%s}\n' \
    "$(id -u)" "$(id -un)" "$(pwd)" "$req" > result.json
