# Accounts and projects

The `account` group reports a caller's projects, allocations and usage, and the projects decide what a job may charge in `attributes.account`. `IRI_ACCOUNT_SOURCE` selects where they come from:

| Source | Projects | Allocations and usage |
|---|---|---|
| `none` (the default) | The project the caller's token names (an AmSC project), if any | None |
| `htcondor` | The caller's projects in the project map, plus the token's project | htcondordb tables, managed with `htcondor-iri allocation` ([Allocations](allocations.md)) |
| `slurm` | The caller's Slurm associations | From Slurm; see [HTCondor-CE](ce.md#accounting-from-slurm) |

## The project map

With `IRI_ACCOUNT_SOURCE = htcondor`, `IRI_ACCOUNT_PROJECT_MAP` names a file that lists each local account's projects, in the format of HTCondor's `CLASSAD_USER_MAPFILE_<name>`:

```
# /etc/condor/projects.map
* alice        physics-lab,chem-lab
* bob          physics-lab
* /^lab_.*$/   shared-lab
```

The first matching line wins. Project names are compared without regard to case. The server rereads the file when it changes; it must be readable by the server's account (`IRI_SERVICE_USER`: `condor` co-located, `htcondor-iri` off-host). Without a map, a caller's only project is the one their token names.

A job's project is stored in the job attribute `IRI_ACCOUNT_ATTRIBUTE` (default `ProjectName`). On an AP, a submit whose `attributes.account` is not one of the caller's projects answers `422`.

## Holding `ProjectName` to a user's projects

Users can set `ProjectName` on their own jobs with `condor_submit` and `condor_qedit`. The server never counts such a value as one of a user's projects, but a project's usage counts every job that names it, whoever submitted it. To have the schedd refuse a project outside the submitter's projects, use the same map on the AP:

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

With `IRI_ACCOUNT_SOURCE = htcondor`, allocations and usage are kept in htcondordb tables: see [Allocations](allocations.md).
