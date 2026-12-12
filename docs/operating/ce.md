# HTCondor-CE

With `IRI_BACKEND = CE` the server fronts an HTCondor-CE. Each job becomes a source job in the CE's schedd, submitted as the caller, and the CE's JobRouter passes it to the site's batch system (Slurm, or an HTCondor pool). This page describes the server co-located on the CE host, `ap.example.org`, started by the CE's `condor_master`. To run it on a host of its own, see [Off-host](offhost.md#in-front-of-an-htcondor-ce).

## Before you start

- htcondordb runs on the CE in ScheddSync mode, mirroring the CE's schedd ([htcondordb](htcondordb.md)).
- The CE's signing key, `/etc/condor-ce/passwords.d/POOL`, signs the server's IDTOKENs. The CE's collector creates it.
- The CE's host certificate, `/etc/grid-security/hostcert.pem` and `hostkey.pem`, is valid for `https://iri.example.org`. The server uses it, as it uses an AP's ([HTTPS](colocated.md#https)), unless `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE` name another.
- The CE's routes send each batch queue's jobs where they belong. The server asks the router before every submit and refuses a job that no route matches.
- htcondor-iri is [installed](install.md) at `/usr/sbin/htcondor-iri`.

## Configure

The server reads the CE's configuration, so its knobs go in `/etc/condor-ce/config.d/`, for example `90-htcondor-iri.conf`:

```
DAEMON_LIST = $(DAEMON_LIST), IRI

IRI_BACKEND = CE
IRI_LISTEN = :443
IRI_PUBLIC_URL = https://iri.example.org

IRI_FACILITY_NAME = Example Facility
IRI_FACILITY_SHORT_NAME = example

# One compute resource per batch queue.
IRI_COMPUTE_RESOURCES = debug short
IRI_COMPUTE_debug_QUEUE = debug
IRI_COMPUTE_debug_DESCRIPTION = Slurm debug partition
IRI_COMPUTE_short_QUEUE = short
IRI_COMPUTE_short_DESCRIPTION = Slurm short partition

IRI_FILESYSTEMS = home
IRI_FILESYSTEM_home_ROOT = /home

IRI_AUTH_PROVIDERS = cilogon
IRI_AUTH_cilogon_TYPE = oidc
IRI_AUTH_cilogon_ISSUER = https://cilogon.org
IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org
IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/cilogon.map

IRI_ACCOUNT_SOURCE = slurm
```

The package's `60-htcondor-iri.conf` in the same directory sets `IRI`, `IRI_ARGS`, `DC_DAEMON_LIST` and `IRI_ADDRESS_FILE`, and gives htcondordb's incident and event tables to the server ([htcondordb](htcondordb.md)); the server logs to `/var/log/condor-ce/iri/IriLog` (`IRI_LOG`).

### Accept the server's IDTOKENs

A CE's schedd and htcondordb do not accept IDTOKENs by default. Add these lines, or uncomment them in the package's `61-htcondor-iri-idtokens.conf`:

```
SCHEDD.SEC_WRITE_AUTHENTICATION_METHODS = $(SCHEDD.SEC_WRITE_AUTHENTICATION_METHODS), IDTOKENS
SCHEDD.SEC_READ_AUTHENTICATION_METHODS = $(SCHEDD.SEC_READ_AUTHENTICATION_METHODS), IDTOKENS
HTCONDORDB.SEC_DEFAULT_AUTHENTICATION_METHODS = $(SEC_DEFAULT_AUTHENTICATION_METHODS), IDTOKENS
```

The server signs each user's token as `<user>@$(UID_DOMAIN)` with the CE's own key.

### Let task jobs run in the local universe

Filesystem tasks are local-universe jobs, which a CE refuses by default. Admit the server's task jobs and nothing else:

```
START_LOCAL_UNIVERSE = TARGET.IriTask =?= true && TARGET.Cmd =?= "/usr/sbin/htcondor-iri" && TARGET.TransferExecutable =?= false && TARGET.Arguments =?= undefined && regexp("^fsop [a-z]+$", TARGET.Args ?: "")
```

`IriTask` alone is not enough: anyone who can submit to the CE can set it. The expression also pins the program and its arguments.

Check the configuration with `sudo env CONDOR_CONFIG=/etc/condor-ce/condor_config htcondor-iri config check`. Then `condor_ce_reconfig`, and check as on an AP ([Co-located on an Access Point](colocated.md#start)), with `condor_ce_q` in place of `condor_q`.

## Queues and routes

Each compute resource submits to the batch queue in `IRI_COMPUTE_<name>_QUEUE`. A job goes to its resource's queue; `attributes.queue_name`, if given, must be that queue. To use another queue, submit to that queue's compute resource. The queue reaches the router as the source job's `queue` attribute, so routes select on it:

```
JOB_ROUTER_ROUTE_Slurm_debug @=jrt
  TargetUniverse = 9
  GridResource = "batch slurm"
  REQUIREMENTS (queue ?: "debug") == "debug"
@jrt
JOB_ROUTER_ROUTE_Slurm_short @=jrt
  TargetUniverse = 9
  GridResource = "batch slurm"
  REQUIREMENTS queue =?= "short"
@jrt
JOB_ROUTER_ROUTE_NAMES = Slurm_debug Slurm_short
```

Before each submit the server runs `condor_ce_job_router_info -match-jobs` (`IRI_CE_JOB_ROUTER_INFO`) on the job it would submit, and answers `422` if no route matches.

## Batch requests

- `IRI_CE_EXCLUSIVE`: what a job asking for `exclusive_node_use` gets. `honor` (the default) asks the batch system for whole nodes; `ignore` does not and notes it on the job; `reject` answers `501`.
- `IRI_CE_MULTINODE`: whether `node_count` above 1 reaches the batch system. The CE's default routes set every job's node count to 1, so it needs routes that keep the source job's `HostNumber`. `auto` (the default) checks each multi-node job's routed form before submitting and answers `501` when the route would drop the node count; `yes` trusts the routes; `no` answers `501`.
- `attributes.account` is passed to the batch system as the account to charge (Slurm `-A`).
- Containers and job updates answer `501`.

## Accounting from Slurm

With `IRI_ACCOUNT_SOURCE = slurm` the server runs `sacctmgr` and `sshare` on the CE host for each caller. A user's Slurm associations are their projects. An association whose limit is set in node TRES minutes gets an allocation in node-hours; the others are listed without one.
