#!/bin/bash
# Slurm associations for the test users, once slurmdbd answers; then slurmctld.
#   alice: alice-proj (default), iri-shared
#   bob:   bob-proj (default)
set -euo pipefail
deadline=$((SECONDS + 120))
until sacctmgr -n -P show cluster >/dev/null 2>&1; do
  (( SECONDS < deadline )) || { echo "slurmdbd did not answer" >&2; exit 1; }
  sleep 1   # poll interval
done
sacctmgr -i add cluster iri >/dev/null 2>&1 || true
sacctmgr -i add account alice-proj,bob-proj,iri-shared Cluster=iri >/dev/null 2>&1 || true
sacctmgr -i add user alice DefaultAccount=alice-proj Account=alice-proj,iri-shared >/dev/null 2>&1 || true
sacctmgr -i add user bob DefaultAccount=bob-proj Account=bob-proj >/dev/null 2>&1 || true
# One association limited in node-minutes, for the account/slurm translation.
sacctmgr -i modify account iri-shared set GrpTRESMins=node=6000 >/dev/null 2>&1 || true
sacctmgr -n -P show assoc format=cluster,account,user
supervisorctl start slurmctld
touch /run/iri-slurm-accounts.done
