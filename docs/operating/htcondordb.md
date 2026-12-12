# htcondordb

Every deployment needs htcondordb on the schedd's host, in ScheddSync mode, mirroring the schedd's queue and history. The server reads from it:

- job status, job listings and finished jobs, so clients polling for status put no load on the schedd;
- finished filesystem tasks and the task listing;
- the job history the `Idempotency-Key` check searches, and the usage behind allocations;
- incidents and events, which it also writes, in the tables `iri_incidents` and `iri_events`;
- allocations and usage, which it also writes, in `iri_allocations`, `iri_allocation_changes`, `iri_usage_ledger` and `iri_usage_running` ([Allocations](allocations.md)).

What still goes to the schedd: submits, cancels and updates, the live-queue part of the `Idempotency-Key` check, unfinished tasks, and a job read in the seconds before the mirror has it.

Without htcondordb, a keyed submit answers `503`, `IRI_ACCOUNT_SOURCE = htcondor` and the CE backend refuse to start, and incidents and events are kept in memory, where they are lost on restart and the `incident` and `event` commands cannot reach them.

## Settings on the schedd's host

```
# Status changes reach the job queue log, which htcondordb follows,
# within 1 second instead of 5.
SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1

# Only the server's identity may write its tables; every other identity,
# the daemons included, can only read them.
HTCONDORDB_TABLE_IRI_INCIDENTS_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_EVENTS_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_ALLOCATIONS_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_ALLOCATION_CHANGES_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_LEDGER_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_RUNNING_OWNER = htcondor-iri@$(UID_DOMAIN)
```

The owner knobs only restrict: the `htcondor-iri` identity still needs `WRITE` authorization through `ALLOW_WRITE`. Incidents and events appear on the public status page, and allocations decide which jobs are accepted, so set the owners before opening the API.

`htcondor-iri` here is `IRI_SERVICE_USER`; change both together.

## Settings for the server

The server finds htcondordb through the collector. `IRI_HTCONDORDB_ADDRESS` names it directly instead.

`IRI_STATUS_STORE = memory` keeps incidents and events in memory on purpose, for development.

## Check

```sh
htcondordb-cli -e "SELECT ClusterId, Owner, JobStatus, IriJob, IriTask FROM jobs"
```

shows the queue as the server sees it: `IriJob` marks the jobs the API submitted and `IriTask` its filesystem tasks. `history` in place of `jobs` shows finished ones.
