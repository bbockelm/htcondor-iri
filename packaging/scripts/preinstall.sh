#!/bin/sh
# The account the off-host server runs as under systemd. Co-located, the
# server runs as condor.
set -e
shell=/bin/false
for s in /usr/sbin/nologin /sbin/nologin; do
	if [ -x "$s" ]; then shell=$s; break; fi
done
getent group htcondor-iri >/dev/null || groupadd -r htcondor-iri
getent passwd htcondor-iri >/dev/null ||
	useradd -r -g htcondor-iri -d /var/lib/htcondor-iri -s "$shell" \
		-c "htcondor-iri server" htcondor-iri
exit 0
