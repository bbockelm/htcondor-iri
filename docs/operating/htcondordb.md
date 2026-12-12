# htcondordb

Every deployment needs htcondordb on the schedd's host, in ScheddSync mode, mirroring the schedd's queue and history. The server reads from it:

- job status, job listings and finished jobs, so clients polling for status put no load on the schedd;
- finished filesystem tasks and the task listing;
- the job history the `Idempotency-Key` check searches, and the usage behind allocations;
- incidents and events, which it also writes, in the tables `iri_incidents` and `iri_events`.

What still goes to the schedd: submits, cancels and updates, the live-queue part of the `Idempotency-Key` check, unfinished tasks, and a job read in the seconds before the mirror has it.

Without htcondordb, a keyed submit answers `503`, `IRI_ACCOUNT_SOURCE = htcondor` and the CE backend refuse to start, and incidents and events are kept in memory, where they are lost on restart and the `incident` and `event` commands cannot reach them.

## Install

htcondordb is a separate package, from [github.com/htcondor/htcondordb](https://github.com/htcondor/htcondordb). On the schedd's host:

1. Install its RPM from the [latest release](https://github.com/htcondor/htcondordb/releases/latest), as its [README](https://github.com/htcondor/htcondordb#install) shows.
2. Uncomment the lines that start it in ScheddSync mode in `/etc/condor/config.d/50-htcondordb.conf` (on a CE, put them in `/etc/condor-ce/config.d/`):

   ```
   DAEMON_LIST     = $(DAEMON_LIST), HTCONDORDB
   DC_DAEMON_LIST  = $(DC_DAEMON_LIST) +HTCONDORDB
   HTCONDORDB_SYNC_SCHEDD = true
   ```

3. Restart the master: `sudo condor_restart -master` (`condor_ce_restart -master` on a CE). `condor_reconfig` does not start a daemon newly in `DC_DAEMON_LIST`.

[Schedd sync mode](https://github.com/htcondor/htcondordb/blob/main/docs/schedd-sync.md) describes the mode and its settings.

## Settings on the schedd's host

The package's `60-htcondor-iri.conf` gives the server's tables to its identity: only it may write them, and every other identity, the daemons included, can only read them.

```
HTCONDORDB_TABLE_IRI_INCIDENTS_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_EVENTS_OWNER = htcondor-iri@$(UID_DOMAIN)
```

The owner knobs only restrict: the `htcondor-iri` identity still needs `WRITE` authorization through `ALLOW_WRITE`. `htcondor-iri` here is `IRI_SERVICE_USER`; to change it, set both knobs in a file of your own after the package's.

A job's state reaches the job queue log, which htcondordb follows, within 5 seconds; for those seconds the server reads the old state. This shortens it to 1 second, at the cost of more frequent writes by the schedd:

```
SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1
```

## Settings for the server

The server finds htcondordb through the collector. `IRI_HTCONDORDB_ADDRESS` names it directly instead.

`IRI_STATUS_STORE = memory` keeps incidents and events in memory on purpose, for development.

## Check

```sh
htcondordb-cli -e "SELECT ClusterId, Owner, JobStatus, IriJob, IriTask FROM jobs"
```

shows the queue as the server sees it: `IriJob` marks the jobs the API submitted and `IriTask` its filesystem tasks. `history` in place of `jobs` shows finished ones.
