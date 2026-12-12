# Allocations

With `IRI_ACCOUNT_SOURCE = htcondor`, each project's compute allocation and the usage charged against it are kept in htcondordb tables. The server keeps the usage current, reports it under `/account`, and checks each job submitted through the API against what its project has left. `htcondor-iri allocation` manages the allocations.

## Tables

| Table | One ad per |
|---|---|
| `iri_allocations` | Allocation: project, amount in node-hours, validity window (`ValidFrom`, `ValidUntil`), `Deleted`. |
| `iri_allocation_changes` | Change to an allocation, and usage adjustment: who (`Actor`), when, what (`Detail`, `Amount`, `OldAmount`, `Delta`) and why (`Reason`). |
| `iri_usage_ledger` | Finished job charged to a project (key `job:<GlobalJobId>`), and adjustment; plus the reconciler's checkpoint. |
| `iri_usage_running` | Job in the queue that has used time so far: running, or run before and now idle, held or completed. Rewritten on every pass. |

Every ledger ad carries `Project`, `Owner`, `NodeHours`, `CoreHours`, `JobHours` and `ChargedAt`. Only the server's identity may write the tables. The package's `60-htcondor-iri.conf` sets their owner knobs on the schedd's host, with the others ([htcondordb](htcondordb.md#settings-on-the-schedds-host)):

```
HTCONDORDB_TABLE_IRI_ALLOCATIONS_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_ALLOCATION_CHANGES_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_LEDGER_OWNER = htcondor-iri@$(UID_DOMAIN)
HTCONDORDB_TABLE_IRI_USAGE_RUNNING_OWNER = htcondor-iri@$(UID_DOMAIN)
```

A project has at most one allocation in force at a time: windows of one project may not overlap. An allocation's usage is the ledger entries charged within its window, plus the queue's jobs while the window is open.

## Accounting

- A job's wall time is `RemoteWallClockTime`, plus the current run for a running job.
- Node-hours are wall hours, each job counting as one node; with `IRI_ACCOUNT_CORES_PER_NODE` set, wall hours × `RequestCpus` ÷ cores per node.
- A job is charged to the project in its `IRI_ACCOUNT_ATTRIBUTE` (default `ProjectName`). Filesystem task jobs and jobs without the attribute are not charged. Project names compare without regard to case.
- A finished job is charged at its `EnteredHistoryTime`.

## The reconciler

The server passes over the mirror every `IRI_ALLOCATION_RECONCILE_INTERVAL` seconds (default 300):

1. It reads the queue's jobs that have used time into `iri_usage_running`.
2. It reads the history from its checkpoint, less 10 minutes, in `EnteredHistoryTime` order, `IRI_ALLOCATION_RECONCILE_PAGE_SIZE` records at a time (default 500), at most `IRI_ALLOCATION_RECONCILE_MAX_PAGES` pages a pass (default 200). Each page's new ledger entries and the advanced checkpoint are written in one transaction.
3. A job that left the queue and is older than the checkpoint is looked up in the history by `GlobalJobId`. Until the history has it, its last usage stays in `iri_usage_running`; after 7 days it is charged from that.

The reconciler starts with the server; its settings, the `IRI_ALLOCATION_*` knobs and `IRI_ACCOUNT_ALLOCATIONS`, `IRI_ACCOUNT_ATTRIBUTE` and `IRI_ACCOUNT_CORES_PER_NODE`, take effect at the next start, not on `condor_reconfig`.

A job is charged once: its ledger key is its `GlobalJobId`, and a pass that rereads it writes nothing. A pass cut short is resumed by the next. `htcondor-iri allocation reconcile-now` runs one pass at once.

## Enforcement

| Knob | Default | Meaning |
|---|---|---|
| `IRI_ALLOCATION_ENFORCEMENT` | `warn` | `none`, `warn` or `deny`. |
| `IRI_ALLOCATION_OVERDRAFT` | `0` | How far a project may go beyond its allocation: node-hours (`50`) or a percentage of the allocation (`10%`). |
| `IRI_ALLOCATION_HOLD_IDLE_JOBS` | `false` | Hold the idle jobs of a project that has nothing left. |

A job submitted through the API with `attributes.account` asks for more than its project has left when:

- with `attributes.duration`, the most it can use, charged by the rules above for that many seconds, is more than the allocation plus overdraft, less usage;
- without one, nothing is left.

Under `warn` the job is accepted, its `status.meta_data` carries `allocation_warning` and `allocation` (`limit`, `used`, `remaining`, `cost`), and the server logs it. Under `deny` the submit answers `403`, and `503` when the tables cannot be read. A project with no allocation in force, and a job with no `attributes.account`, are not checked.

Jobs submitted to the schedd directly are not checked at submit. With `IRI_ALLOCATION_HOLD_IDLE_JOBS = true`, after each pass the server holds every idle job of a project that has nothing left, however it was submitted, with the hold reason `htcondor-iri: project <project> has used its allocation`, and releases them once the project has node-hours again. Running jobs are left to finish. It acts as each job's owner.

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
| `allocation usage -project P [-user U] [-entries N] [-json]` | Usage under the allocation in force, the newest ledger entries, the queue's jobs. |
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
