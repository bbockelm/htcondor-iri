#!/bin/sh
# Started by the CE's condor_master; the server logs to stderr.
exec /usr/sbin/htcondor-iri serve -debug >>/var/log/condor-ce/IriLog 2>&1
