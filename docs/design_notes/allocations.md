# Allocations in htcondordb

Allocations for `IRI_ACCOUNT_SOURCE = htcondor` live in four htcondordb tables owned by the server's identity: `iri_allocations`, `iri_allocation_changes`, `iri_usage_ledger` and `iri_usage_running`. Operators change them with `htcondor-iri allocation`; [Allocations](../operating/allocations.md) describes the behavior.

## Ledger

- One ledger ad per finished job, keyed `job:<GlobalJobId>` (`job:<cluster>.<proc>#<QDate>` without one). Writes replace by key, so charging a job twice writes the same ad.
- htcondordb transactions cover one table. Each page of new entries is written in one transaction with the checkpoint, which lives in the ledger table as a `MyType = "IriUsageCheckpoint"` ad.
- The history is read in insertion order through htcondordb's watch of the history archive. The archive is append-only; its watch cursor holds a per-shard commit sequence and an epoch, survives a clean htcondordb restart, and catch-up from it replays what was added after it, oldest first, ending with a synced event. The checkpoint stores that cursor with the last record's key and `EnteredHistoryTime`. There is no newest-first read in insertion order: `TopK` orders by an attribute, and seq-cursor queries lease their snapshot for minutes.
- `EnteredHistoryTime` comes from the job's terminal-status transition, not from when the record reached the history, so a job that stayed in the queue after it finished arrives with an old one. In insertion order it is still after the cursor.
- The watch answers a cursor it no longer holds (rotated past, truncated, a new epoch after a crash) with a reset event. The reconciler then records the log's end (`WatchHead`), reads by `EnteredHistoryTime` from `IRI_ALLOCATION_RECONCILE_FALLBACK_WINDOW` before the newest time it had read (with `TopK`, paged, skipping keys the ledger has, resumable across passes), and follows the log from the recorded end; the log pages until it catches up skip keys the ledger has. A checkpoint from before this change (a time watermark only) takes the same path.
- `iri_usage_running` remembers every job seen in the queue with usage until the history has it, looked up by `GlobalJobId`, and charges it from its last queue snapshot after `IRI_ALLOCATION_DEPARTED_TTL`: for records the history loses before they are read.
- Usage sums use htcondordb's server-side aggregate (`COUNT`, `SUM`) over the ledger and running tables; no request reads per-job rows.

## Running usage

A queue job's usage is `RemoteWallClockTime` plus, while it runs, the time since `ShadowBday` (else `JobCurrentStartDate`), as `condor_q` computes run time. The running table is rewritten each pass. A job in both the queue and the history in one pass is charged from the history and left out of the running table; so is a completed or removed job still in the queue whose ledger entry exists. Between a pass's ledger write and its running-table write a finished job can be counted twice; the next pass corrects it.

## Policy

- At most one allocation of a project is in force at a time; windows may not overlap. An allocation's usage is the ledger within its window plus the queue while it is open.
- Left = allocation + overdraft − used − running − reserved. An idle or user-held API job (`IriJob =?= true`, task jobs excluded) reserves its `AllowedExecuteDuration` at its size; jobs submitted another way reserve nothing; each run may use the whole limit again, so time already used does not reduce it. Jobs held by the enforcer reserve nothing, or holding them could never free their own reservation.
- "Asks for more than is left": with `attributes.duration`, the node-hours that duration can use at the job's size against what is left; without one, only when nothing is left. An update is checked only when it raises the job's limit, with the job's own reservation (its running-table row) given back first.
- A project with no allocation in force: refused under `deny`, warned under `warn`.
- The server never holds, releases or edits a job submitted outside the API; those jobs are only charged. With `IRI_ALLOCATION_HOLD_IDLE_JOBS`, the reconciler admits each project's idle and enforcer-held API jobs oldest first while they fit what is left (after user-held reservations), holds the idle ones that do not and releases the held ones that do. The decision for each job does not depend on whether it is idle or held, so a second pass over the same state changes nothing. The API-job filter is applied twice: in the constraint of the mirror query that selects the jobs, and on every returned ad in Go; the hold and release constraints sent to the schedd carry it too. A `SUBMIT_REQUIREMENT` cannot see a balance without a mapfile the server would have to write and the schedd reread.

## Authorization

The commands authenticate as `IRI_SERVICE_USER`, as the incident commands do: htcondordb's table owner knobs admit only that identity's writes. Each change records the local account (and `SUDO_USER`) as its actor.

## Configuration

`IRI_ACCOUNT_ALLOCATIONS` is imported once, with the allocation id the configured allocation always had (a name-based UUID of the facility and project), so API ids do not change. `IRI_ACCOUNT_DEFAULT_ALLOCATION` creates the same derived allocation the first time a project is read; two servers doing so write identical ads.
