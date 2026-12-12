# Accounts and projects

The `account` group reports a caller's projects, allocations and usage, and the projects decide what a job may charge in `attributes.account`. `IRI_ACCOUNT_SOURCE` selects where they come from:

| Source | Projects | Allocations and usage |
|---|---|---|
| `none` (the default) | The project the caller's token names (an AmSC project), if any | None |
| `htcondor` | The caller's projects in the project map, plus the token's project | Configured allocations; usage from job history in htcondordb |
| `slurm` | The caller's Slurm associations | From Slurm; see [HTCondor-CE](ce.md#accounting-from-slurm) |

## The project map

With `IRI_ACCOUNT_SOURCE = htcondor`, `IRI_ACCOUNT_PROJECT_MAP` names a file that lists each local account's projects, in the format of HTCondor's `CLASSAD_USER_MAPFILE_<name>`:

```
# /etc/condor/projects.map
* alice        physics-lab,chem-lab
* bob          physics-lab
* /^lab_.*$/   shared-lab
```

The first matching line wins. Project names are compared without regard to case. The server rereads the file when it changes; it must be readable by `htcondor-iri`. Without a map, a caller's only project is the one their token names.

A job's project is stored in the job attribute `IRI_ACCOUNT_ATTRIBUTE` (default `ProjectName`). On an AP, a submit whose `attributes.account` is not one of the caller's projects answers `422`.

## Holding `ProjectName` to a user's projects

Users can set `ProjectName` on their own jobs with `condor_submit` and `condor_qedit`. The server never counts such a value as one of a user's projects, but a project's usage counts every job that names it, so any user can add to another project's usage unless the schedd refuses it. Use the same map on the AP:

```
SCHEDD_CLASSAD_USER_MAP_NAMES = $(SCHEDD_CLASSAD_USER_MAP_NAMES) Projects
CLASSAD_USER_MAPFILE_Projects = /etc/condor/projects.map
SUBMIT_REQUIREMENT_NAMES = $(SUBMIT_REQUIREMENT_NAMES) Project
SUBMIT_REQUIREMENT_Project = TARGET.ProjectName is undefined || stringListIMember(TARGET.ProjectName, userMap("Projects", TARGET.Owner))
SUBMIT_REQUIREMENT_Project_REASON = "ProjectName is not one of your projects"
PROTECTED_JOB_ATTRS = $(PROTECTED_JOB_ATTRS) ProjectName
```

The requirement checks each submission, the API's included, and `PROTECTED_JOB_ATTRS` stops `condor_qedit` from changing the attribute later. List in the map every AmSC project users charge, or the schedd refuses their API submissions too.

## Allocations

HTCondor schedules by fair share and keeps no allocations, so an allocation exists only where the configuration sets one, in node-hours:

```
IRI_ACCOUNT_ALLOCATIONS = physics-lab:50000 chem-lab:1000
IRI_ACCOUNT_DEFAULT_ALLOCATION = 0
```

Project names here must match the job attribute exactly. A project not listed gets `IRI_ACCOUNT_DEFAULT_ALLOCATION`; when that is 0, the project has no allocation.

Usage is summed over the finished jobs in htcondordb's history whose `ProjectName` is the project, filesystem tasks excluded. Each job counts its wall-clock hours as node-hours; with `IRI_ACCOUNT_CORES_PER_NODE` set, it counts wall-clock hours × requested cores ÷ cores per node instead. A project allocation's usage is every user's; a user allocation's is the caller's own. One computation reads at most `IRI_ACCOUNT_HISTORY_LIMIT` history records (default 100000).
