#!/bin/sh
# The account the server runs as: off-host under systemd, and co-located
# after it gives up root.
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
