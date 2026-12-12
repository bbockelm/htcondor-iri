# Allocations

With `IRI_ACCOUNT_SOURCE = htcondor`, each project's compute allocation and the usage charged against it are kept in htcondordb tables. The server keeps the usage current, reports it under `/account`, and checks each job submitted through the API against what its project has left. `htcondor-iri allocation` manages the allocations.

## Tables

| Table | One ad per |
|---|---|
| `iri_allocations` | Allocation: project, amount in node-hours, validity window (`ValidFrom`, `ValidUntil`), `Deleted`. |
| `iri_allocation_changes` | Change to an allocation, and usage adjustment: who (`Actor`), when, what (`Detail`, `Amount`, `OldAmount`, `Delta`) and why (`Reason`). |
| `iri_usage_ledger` | Finished job charged to a project (key `job:<GlobalJobId>`), and adjustment; plus the reconciler's checkpoint. |
| `iri_usage_running` | Job in the queue that has used time so far (running, or run before and now idle, held or completed), or that reserves time (`Reserved`). Rewritten on every pass. |

Every ledger ad carries `Project`, `Owner`, `NodeHours`, `CoreHours`, `JobHours` and `ChargedAt`. Only the server's identity may write the tables. The package's `60-htcondor-iri.conf` sets their owner knobs on the schedd's host, with the others ([htcondordb](htcondordb.md#settings-on-the-schedds-host)):

```
HTCONDORDB_TABLE_IRI_ALLOCATIONS_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_ALLOCATION_CHANGES_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_LEDGER_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_RUNNING_OWNER = htcondor-iri@$(UID_DOMAIN)
```

A project has at most one allocation in force at a time: windows of one project may not overlap. An allocation's usage is the ledger entries charged within its window, plus the queue's jobs while the window is open.

What a project has left is its allocation, plus the overdraft, less its usage, less what its queued jobs reserve. API allocation entries carry it as `remaining`, with `reserved` and `reserved_jobs`.

## Accounting

- A job's wall time is `RemoteWallClockTime`, plus the current run for a running job.
- Node-hours are wall hours, each job counting as one node; with `IRI_ACCOUNT_CORES_PER_NODE` set, wall hours × `RequestCpus` ÷ cores per node.
- A job is charged to the project in its `IRI_ACCOUNT_ATTRIBUTE` (default `ProjectName`). Filesystem task jobs and jobs without the attribute are not charged. Project names compare without regard to case.
- A finished job is charged at its `EnteredHistoryTime`.
- A job submitted through the API (`IriJob = true`), idle or held by its user, with `attributes.duration` reserves the node-hours that duration can use at its size. A job without a duration reserves nothing, and so does every job submitted another way, whatever `allowed_execute_duration` it sets. Jobs the server held for their allocation reserve nothing while held.

## The reconciler

The server passes over the mirror every `IRI_ALLOCATION_RECONCILE_INTERVAL` seconds (default 300):

1. It reads the queue's jobs that have used or reserve time into `iri_usage_running`.
2. It reads the history in the order htcondordb added the records (its watch log of the history archive), from the position in its checkpoint, `IRI_ALLOCATION_RECONCILE_PAGE_SIZE` records at a time (default 500), at most `IRI_ALLOCATION_RECONCILE_MAX_PAGES` pages a pass (default 200). Each page's ledger entries and the new position are written in one transaction. A record added late with an old `EnteredHistoryTime` is still read. A pass that reaches the page limit leaves the rest to the next.
3. A job that left the queue and is not in the history is looked up there by `GlobalJobId`. Until the history has it, its last usage stays in `iri_usage_running`; after `IRI_ALLOCATION_DEPARTED_TTL` seconds (default 604800) it is charged from that.

The reconciler starts with the server; its settings, the `IRI_ALLOCATION_*` knobs and `IRI_ACCOUNT_ALLOCATIONS`, `IRI_ACCOUNT_ATTRIBUTE` and `IRI_ACCOUNT_CORES_PER_NODE`, take effect at the next start, not on `condor_reconfig`.

When htcondordb's log no longer holds the checkpoint's position (the history rotated past it or was truncated, or htcondordb restarted after a crash), the server logs a warning naming the last record it read, reads the history by `EnteredHistoryTime` from `IRI_ALLOCATION_RECONCILE_FALLBACK_WINDOW` seconds (default 86400) before the newest record it had read, charges the jobs the ledger lacks, and follows the log from its end. Records that left the history before that window are not charged.

A job is charged once: its ledger key is its `GlobalJobId`. `htcondor-iri allocation reconcile-now` runs one pass at once.

## Enforcement

| Knob | Default | Meaning |
|---|---|---|
| `IRI_ALLOCATION_ENFORCEMENT` | `warn` | `none`, `warn` or `deny`. |
| `IRI_ALLOCATION_OVERDRAFT` | `0` | How far a project may go beyond its allocation: node-hours (`50`) or a percentage of the allocation (`10%`). |
| `IRI_ALLOCATION_HOLD_IDLE_JOBS` | `false` | Hold idle jobs that what their project has left does not cover (below). |

A job submitted through the API with `attributes.account` asks for more than its project has left when:

- with `attributes.duration`, the most it can use, charged by the rules above for that many seconds, is more than what is left;
- without one, nothing is left.

An update of a queued job that raises what it may use (a longer duration, more cores, or no duration where it had one) is checked the same way, after the job's own reservation is given back. An update that asks for no more is not checked.

A job for a project with no allocation in force is refused under `deny` and accepted with a warning under `warn`.

Under `warn` the job or update is accepted, its `status.meta_data` carries `allocation_warning` and, for a project with an allocation, `allocation` (`limit`, `used`, `reserved`, `remaining`, `cost`), and the server logs it. Under `deny` it answers `403` (title `Allocation exceeded` or `No allocation`), and `503` when the tables cannot be read. A job with no `attributes.account` is not checked.

Jobs submitted to the schedd directly are not checked, held, released or changed by the server; only their usage is charged. With `IRI_ALLOCATION_HOLD_IDLE_JOBS = true`, after each pass the server takes each project's idle jobs submitted through the API and the jobs it held, oldest first, and admits each that fits what is left after the jobs before it: a job with a limit when its reservation fits, one without when anything is left. It holds the idle jobs that do not fit, with the hold reason `htcondor-iri: project <project> has not enough of its allocation left for this job`, and releases the held ones that do. Running jobs are left to finish. It acts as each job's owner. Jobs it held for a project that no longer has an allocation in force are released.

## Configuration import

`IRI_ACCOUNT_ALLOCATIONS` (`project:node-hours` entries) is imported once: at start, each listed project that never had an imported allocation gets an open-ended one. Later changes to the knob are not read; manage allocations with the commands below and remove it. `IRI_ACCOUNT_DEFAULT_ALLOCATION`, when positive, gives a project that never had an allocation one of that many node-hours the first time its allocations are read or a job is submitted for it through the API.

## Commands

The commands write as the server's own identity (`IRI_SERVICE_USER`), the tables' owner, like the [incident commands](incidents.md): co-located as root; off-host as `htcondor-iri` with `CONDOR_CONFIG=/etc/htcondor-iri/condor_config`. Each records the local account that ran it (and `SUDO_USER`) as the change's actor, and takes `-config FILE`. The commands that change the tables also send the change to the running server, which records it in its audit journal as `app.iri.allocation` ([Co-located: audit journal](colocated.md#audit-journal)).

| Command | Does |
|---|---|
| `allocation list [-project P] [-all] [-json]` | Allocations with amount, usage and remaining node-hours. |
| `allocation show ID\|PROJECT [-json]` | One allocation, its usage, and the project's change records. |
| `allocation create -project P -amount N [-from T] [-until T] [-note S] -reason R` | A new allocation. Times are `now`, `+/-duration` or RFC 3339. |
| `allocation set ID\|PROJECT [-amount N] [-from T] [-until T\|none] [-note S] -reason R` | Change one. |
| `allocation adjust -project P (-credit N \| -debit N) -reason R` | A ledger entry giving back or charging node-hours. |
| `allocation expire ID\|PROJECT [-at T] -reason R` | End the window. |
| `allocation delete ID -reason R` | Mark deleted; the ad and its changes stay. |
| `allocation usage -project P [-user U] [-entries N] [-json]` | Usage and reservations under the allocation in force, the newest ledger entries, the queue's jobs. |
| `allocation reconcile-now [-json]` | One reconciler pass, holding and releasing jobs as the server does when `IRI_ALLOCATION_HOLD_IDLE_JOBS` is set. |

```sh
htcondor-iri allocation create -project physics-lab -amount 50000 -from 2027-01-01T00:00:00Z -until 2028-01-01T00:00:00Z -reason "FY27 award"
htcondor-iri allocation adjust -project physics-lab -credit 120 -reason "jobs lost to the 2027-02-03 outage"
htcondor-iri allocation show physics-lab
```

## Check

```sh
htcondordb-cli -e "SELECT Project, Owner, NodeHours, ChargedAt FROM iri_usage_ledger WHERE Kind == \"job\""
```

lists the charged jobs. `allocation show` prints the time of the last pass.
