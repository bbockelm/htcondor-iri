#!/bin/bash
# Run by htcondor/mini's /start.sh just before supervisord starts
# condor_master (installed as /root/config/pre-exec.sh).
set -euo pipefail

# The pool signing key that IDTOKENs are minted with. Created once; a
# restarted container keeps it, so tokens minted before a restart still work.
if [[ ! -s /etc/condor/passwords.d/POOL ]]; then
    head -c 48 /dev/urandom | base64 -w0 | condor_store_cred add -c -i -
fi
test -s /etc/condor/passwords.d/POOL

# htcondor-iri's knobs, from the slot mounted at /opt/htcondor-iri.
rm -f /etc/condor/config.d/70-htcondor-iri-*.conf
shopt -s nullglob
for f in /opt/htcondor-iri/config.d/*.conf; do
    cp "$f" "/etc/condor/config.d/70-htcondor-iri-$(basename "$f")"
done
shopt -u nullglob

# htcondor-iri under condor_master: off unless asked for and present.
rm -f /etc/condor/config.d/61-htcondor-iri-enable.conf
if [[ "${IRI_ENABLE:-false}" == "true" ]]; then
    if [[ ! -x /usr/sbin/htcondor-iri ]]; then
        echo "IRI_ENABLE=true but /usr/sbin/htcondor-iri is missing or not executable" >&2
        exit 1
    fi
    echo 'DAEMON_LIST = $(DAEMON_LIST), IRI' > /etc/condor/config.d/61-htcondor-iri-enable.conf
fi
