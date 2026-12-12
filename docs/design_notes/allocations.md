# Allocations in htcondordb

Allocations for `IRI_ACCOUNT_SOURCE = htcondor` live in four htcondordb tables owned by the server's identity: `iri_allocations`, `iri_allocation_changes`, `iri_usage_ledger` and `iri_usage_running`. Operators change them with `htcondor-iri allocation`; [Allocations](../operating/allocations.md) describes the behavior.

## Ledger

- One ledger ad per finished job, keyed `job:<GlobalJobId>` (`job:<cluster>.<proc>#<QDate>` without one). Writes replace by key, so charging a job twice writes the same ad.
- htcondordb transactions cover one table. Each page of new entries is written in one transaction with the checkpoint, which lives in the ledger table as a `MyType = "IriUsageCheckpoint"` ad.
- The checkpoint is a watermark on `EnteredHistoryTime`: every record below it has been read. History is read in ascending order with htcondordb's `TopK`; a page that ends inside one second rereads that second, and a page made of one second reads it whole.
- `EnteredHistoryTime` comes from the job's terminal-status transition, not from when the record reached the history. A job that stays in the queue after it finishes enters the history below the watermark. Each pass rereads 10 minutes below the watermark for late mirror writes; a job older than that is found through `iri_usage_running`, which remembers every job seen in the queue with usage until the history has it (looked up by `GlobalJobId`), or charges it from its last queue snapshot after 7 days.
- htcondordb seq cursors are not used as the checkpoint: their snapshot lease expires between passes.
- Usage sums use htcondordb's server-side aggregate (`COUNT`, `SUM`) over the ledger and running tables; no request reads per-job rows.

## Running usage

A queue job's usage is `RemoteWallClockTime` plus, while it runs, the time since `ShadowBday` (else `JobCurrentStartDate`), as `condor_q` computes run time. The running table is rewritten each pass. A job in both the queue and the history in one pass is charged from the history and left out of the running table. Between a pass's ledger write and its running-table write a finished job can be counted twice; the next pass corrects it.

## Policy

- At most one allocation of a project is in force at a time; windows may not overlap. An allocation's usage is the ledger within its window plus the queue while it is open.
- "Asks for more than is left": with `attributes.duration`, the node-hours that duration can use at the job's size against the limit (allocation plus overdraft) less usage; without one, only when nothing is left. Queued jobs' remaining durations are not reserved.
- Jobs submitted outside the API are handled after the fact: with `IRI_ALLOCATION_HOLD_IDLE_JOBS`, the reconciler holds an exhausted project's idle jobs as their owners and releases them when the balance recovers. A `SUBMIT_REQUIREMENT` cannot see a balance without a mapfile the server would have to write and the schedd reread.

## Authorization

The commands authenticate as `IRI_SERVICE_USER`, as the incident commands do: htcondordb's table owner knobs admit only that identity's writes. Each change records the local account (and `SUDO_USER`) as its actor.

## Configuration

`IRI_ACCOUNT_ALLOCATIONS` is imported once, with the allocation id the configured allocation always had (a name-based UUID of the facility and project), so API ids do not change. `IRI_ACCOUNT_DEFAULT_ALLOCATION` creates the same derived allocation the first time a project is read; two servers doing so write identical ads.
