#!/bin/sh
# Stand-in for `htcondor-iri fsop <op>` in the first tests: reads the request
# (the spooled request.json in the job's working directory, or else the first
# argument) and writes result.json there, recording who ran it and where.
set -eu
if [ -f request.json ]; then
    req=$(cat request.json)
else
    req=$1
fi
printf '{"uid":%s,"user":"%s","cwd":"%s","request":%s}\n' \
    "$(id -u)" "$(id -un)" "$(pwd)" "$req" > result.json
