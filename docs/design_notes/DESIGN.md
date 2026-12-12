# htcondor-iri: an IRI Facility API endpoint for HTCondor

Status: draft, 2026-12-11.
Target contract: IRI Facility API v2.0.0, `doe-iri/iri-facility-api-docs` commit `dd6be3096c3125c06ea7b41bd81bebc16859a0ed` (2026-12-02), file `specification-v2/openapi/all_spec_v2.yaml`.
Repository: `github.com/bbockelm/htcondor-iri`.

## 1. Summary

`htcondor-iri` is one Go binary that serves the DOE IRI Facility API in front of one HTCondor schedd. A deployment is configured for one of two backends:

- **AP mode**: beside an HTCondor Access Point. Jobs run in the HTCondor pool behind that AP.
- **CE mode**: on an HTCondor-CE host. Jobs pass through the CE's JobRouter to the site's batch system (Slurm first).

Each deployment stands alone. There is no central service, so losing one AP or CE affects only its own endpoint. A site that runs both an AP and a CE runs two deployments.

A deployment runs either on the AP or CE host, under the same `condor_master` as the schedd, or on a separate host that reaches the schedd over the network (section 3.7).

The repository is separate from golang-htcondor and imports golang-htcondor as a library.

### Goals

- Serve the IRI v2 groups `facility`, `status`, `account`, `compute`, `filesystem`, `storage` and `task` in both modes, with whatever is unsupported answered by `501`.
- Run unmodified IRI clients against it: the AmSC toolkit (`amscrot-py`), the generated `amsc-iri-v2` client, and the IRI example scripts.
- Pass IRI's own validator (`verification/site-validation.py`) with only the operations we declare unimplemented failing.
- Accept AmSC Keycard tokens, the identity that IRI clients already carry across facilities.
- Keep state in HTCondor wherever HTCondor already holds it: jobs, tasks and idempotency keys live in the schedd, and reads come from its htcondordb mirror.

### Non-goals

- Data movement. IRI v2 defines no transfer operation.
- Fronting more than one schedd from one deployment.
- A web UI, MCP, connectors, or anything else htcondor-api offers.

## 2. The IRI API in brief

- 48 operations in seven groups. `facility` and `status` are public. The other groups need a bearer token.
- `compute`: submit (`POST /api/v2/compute/job/{resource_id}`), update (`PUT .../{job_id}`), get, list, cancel. Request body is `JobSpec`, modeled on PSI/J. Job states are `new`, `queued`, `held`, `active`, `completed`, `failed`, `canceled`.
- `filesystem`: 19 POSIX-style operations on a resource's filesystem (`ls`, `stat`, `head`, `tail`, `view`, `checksum`, `file`, `mkdir`, `rm`, `mv`, `cp`, `symlink`, `chmod`, `chown`, `compress`, `extract`, `upload`, `download`). Each returns a task id; the result is read from `task`.
- `storage`: storage locations and access endpoints for a storage resource. `AccessProtocol` is `globus`, `xrootd` or `s3`.
- `status`: resources, incidents and events.
- `account`: capabilities, projects, project allocations, user allocations, `whoami`. An `AllocationEntry` needs a numeric `allocation`, `usage` and a `unit`, and the units are `urn:doe-iri:allocation:compute:node-hours` and `urn:doe-iri:allocation:storage:bytes`.
- Resources carry a registered `resource_type` URN (`urn:doe-iri:resource:...`) and HAL `_links`. Operation links carry registered relations, and the deployed OpenAPI document binds each one through `x-iri-relation`.
- `Idempotency-Key` on submit and update: a replay with the same body returns the job with `Idempotency-Key-Reply: hit`; a different body returns `422`; a concurrent duplicate returns `409` with `Retry-After`.

### The clients we must work with

| Client | What it is | What it relies on |
|---|---|---|
| `amscrot-py` (`doe-iri/iri-facility-api-toolkit`) | The AmSC orchestration toolkit | Probes `/api/v2/openapi.json` then `/api/v1/openapi.json` to pick a version. Uses the generated clients. Polls job status until terminal. Fetches stdout/stderr by `filesystem` download tasks on the paths given in the `JobSpec`. |
| `amsc-iri-v2` 1.0.0, `amsc-iri` 1.2.0 | OpenAPI-generated Python clients, pinned by the toolkit | Strict model parsing: an unknown enum value or a missing required field is a client-side error. |
| `iri-facility-api-examples` | Example scripts (`genesis_hackathon/01..10`) and notebooks | Raw `requests` with `Authorization: Bearer`. Typical submit is `/bin/bash -lc "<commands>"` with absolute `stdout_path`, `duration`, `queue_name`, `account`. |
| `iri-facility-api-toolkit-mcp` | An MCP server built on the toolkit | Same as the toolkit. |
| AmSC RIG | Gateway that fronts facilities at `/rig/external/<site>` | A facility registered with AmSC and a standard `/api` path prefix. |

Practice at the existing facilities: ALCF answers `501` for `ResourceSpec` fields it does not support; ESnet accepts `queue_name` and `account` and ignores them; ESnet accepts AmSC tokens on v2.

## 3. Architecture

```
            IRI client (amscrot, scripts, notebooks)
                         │  HTTPS, Bearer token
                         ▼
┌──────────────────────── htcondor-iri serve ──────────────────┐
│ generated server (pinned v2 spec) ── Authenticator ── Mapper │
│        │                                                     │
│   Compute (AP | CE)   Tasks   Account   Status   Storage      │
│        │                │                  │                 │
│        │                │                  └── htcondordb    │
│        │                │                    (mirror reads,  │
│        │                │                     incidents)     │
└────────┼────────────────┼────────────────────────────────────┘
         │ cedar, authenticated as the mapped user
         ▼
   schedd (AP or CE) ── vanilla jobs ─────────► pool / batch system
                     └─ local-universe task jobs: `htcondor-iri fsop`
                        runs as the user on the schedd host
```

### 3.1 Packages

- `iri`: builds the `http.Handler`. It takes its dependencies as interfaces and holds no mode logic:
  - `Authenticator`: bearer token → verified claims.
  - `Mapper`: claims → local user name (or refusal).
  - `Compute`: submit, update, get, list, cancel for one resource.
  - `Tasks`: submit, get, list, delete filesystem tasks.
  - `Account`, `Status`, `Storage`: read-only sources.
- `backend/ap`, `backend/ce`: the `Compute` and `Status` implementations for each mode.
- `tasks`: filesystem tasks as local-universe jobs (section 4.9), shared by both modes.
- `fsop`: the filesystem operations themselves, on `os.Root`. Runs inside a task job, never in the server.
- `account/htcondor`, `account/slurm`: `Account` sources. The choice is a config setting, not tied to mode.
- `auth/amsc`, `auth/oidc`: `Authenticator` implementations.
- `store`: incidents and events as htcondordb tables, and the off-host issuer keystore with its envelope encryption (section 3.5).
- `cmd/htcondor-iri`: the single binary, with the subcommands in section 3.6.

If htcondor-api later wants to serve IRI, it mounts the `iri` handler with its own `Authenticator` and nothing else moves.

### 3.2 Contract code generation

Server types and the router are generated from the pinned official YAML (`oapi-codegen`, strict server mode). Any schema change in the pinned spec becomes a compile error.

The served `/api/v2/openapi.json` is the official document plus a deployment overlay: `servers`, `securitySchemes`, the `x-iri-relation` bindings, and removal of operations this deployment does not implement. Moving the pin to a newer spec commit is a deliberate change with its own PR, and that PR reruns the full client matrix (section 6.4).

### 3.3 Dependencies

- `github.com/htcondor/golang-htcondor` root module: schedd client (local and remote submit, query, act, edit, history, file transfer, reschedule), submit-file parser, configuration, `mapfile`, `LoadSigningKeys`, `droppriv`.
- `github.com/htcondor/golang-htcondor/webapi/idempotency`: the submission idempotency guard (section 4.10).
- `github.com/PelicanPlatform/classad/collections/crypt`: envelope encryption (section 3.5).
- golang-cedar `security`: IDTOKEN minting and client security configuration.
- `github.com/PelicanPlatform/classad/dbrpc`: the htcondordb client.
- Not `webapi/httpserver`. Its auth is built for browser sessions and API keys, and importing it pulls in the whole webapp.

One small upstream change in golang-htcondor comes first:

- export the master-key helpers that `webapi/httpserver/masterkey.go` keeps unexported (`signingKEKs`, `openOrCreateMaster`), so the off-host keystore uses them instead of a third copy;

### 3.4 Configuration

Everything an administrator sets lives in HTCondor configuration, read with golang-htcondor's config package, with an `IRI_` prefix. HTCondor admins already manage that configuration with their usual tools, and `condor_config_val` reads it. Co-located with a CE, the binary reads the CE's configuration (`CONDOR_CONFIG=/etc/condor-ce/condor_config`), so the knobs go in `/etc/condor-ce/config.d/`. Off-host, it reads its own HTCondor configuration (section 3.7).

```
IRI_BACKEND = AP                        # AP or CE
IRI_TOPOLOGY = COLOCATED                # COLOCATED or REMOTE (section 3.7)
IRI_SCHEDD_NAME =                       # REMOTE: the target schedd (or IRI_SCHEDD_ADDRESS)
IRI_LISTEN = :8443
IRI_MAX_REQUEST_BYTES = 1048576         # JSON bodies; an upload's is bounded by IRI_TASK_UPLOAD_SIZE_LIMIT
IRI_HTTP_READ_TIMEOUT = 300             # seconds: whole request, body included
IRI_HTTP_WRITE_TIMEOUT = 300            # seconds: the operation and its answer

# Facility and site
IRI_FACILITY_NAME = Center for High Throughput Computing
IRI_FACILITY_SHORT_NAME = chtc
IRI_FACILITY_URL = https://chtc.cs.wisc.edu
IRI_SITE_NAME = UW-Madison
IRI_SITE_LOCATION = Madison, WI

# Compute resources: AP mode has one; CE mode has one per batch queue
IRI_COMPUTE_RESOURCES = pool
IRI_COMPUTE_pool_DESCRIPTION = CHTC HTC pool
IRI_COMPUTE_pool_QUEUE = default        # CE mode: the batch queue name

# Filesystem resources
IRI_FILESYSTEMS = home staging
IRI_FILESYSTEM_home_ROOT = /home
IRI_FILESYSTEM_home_LOGICAL_NAME = home
IRI_FILESYSTEM_staging_ROOT = /staging
IRI_FILESYSTEM_staging_LOGICAL_NAME = project

# Authentication
IRI_AUTH_PROVIDERS = amsc cilogon
IRI_AUTH_amsc_TYPE = amsc_keycard
IRI_AUTH_amsc_ISSUER = <AmSC Keycard issuer URL>
IRI_AUTH_amsc_AUDIENCE = https://iri.chtc.wisc.edu
IRI_AUTH_amsc_PROJECT_MAP = /etc/htcondor-iri/amsc_projects.map
IRI_AUTH_cilogon_TYPE = oidc
IRI_AUTH_cilogon_ISSUER = https://cilogon.org
IRI_AUTH_cilogon_AUDIENCE = <the CILogon client id registered for this server>
IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/cilogon.map

# Accounting
IRI_ACCOUNT_SOURCE = htcondor           # htcondor, slurm or none
IRI_ACCOUNT_ATTRIBUTE = ProjectName
IRI_ACCOUNT_PROJECT_MAP = /etc/condor/projects.map   # "* <user> <project>,<project>" (CLASSAD_USER_MAPFILE format)

# htcondordb on the schedd host (ScheddSync mode); empty = locate it through the collector
IRI_HTCONDORDB_ADDRESS =

# Idempotency (section 4.10)
IRI_IDEMPOTENCY_HISTORY_WINDOW = 86400  # seconds

IRI_STATE_DIR = /var/lib/htcondor-iri   # off-host only: the issuer keystore
```

Resource ids are kept in `ids.json` in `IRI_STATE_DIR`, by key (`facility`, `site`, `compute/<name>`, `filesystem/<name>`, `service/pelican`). A key the file does not hold is seeded with a UUIDv5 of the facility short name, the kind and the configured name, so deployments from before the file keep their ids; `IRI_*_ID` knobs override the file, `htcondor-iri resource rename` moves an id to a new name, and `config check` and `self-test` warn about ids stored records name that no configured resource has. `htcondor-iri config check` prints them.

Static facts come from configuration. Facts that operators change while the service runs (incidents, events, the service mode and resource status overrides) live in htcondordb and are managed with the CLI, the API's admin operations or the web interface ([admin actions](admin-actions.md)).

### 3.5 State

| State | Where | Why there |
|---|---|---|
| Facility, sites, resources, roots, auth, policy | HTCondor configuration | Static, admin-owned. |
| Jobs | Schedd queue and history | They are HTCondor jobs. |
| Filesystem tasks | Schedd queue and history (local-universe jobs, section 4.9) | Durable, run as the user, no second task store. |
| Idempotency keys | `IdempotencyKey` job attribute; the live queue, and history from htcondordb | The guard golang-htcondor already ships (section 4.10). |
| Job and task reads (status, history, listings, usage) | htcondordb mirror | No schedd load from polling clients. |
| Incidents, events | htcondordb tables `iri_incidents`, `iri_events` | Changed at runtime by operators. |
| Service mode, resource status overrides | htcondordb table `iri_service` ([admin actions](admin-actions.md)) | Changed at runtime by operators; shared by every server process. |
| Allocations, usage ledger | htcondordb tables `iri_allocations`, `iri_allocation_changes`, `iri_usage_ledger`, `iri_usage_running` ([allocations](allocations.md)) | Changed by operators; usage folded in from history by the server. |
| SciTokens issuer keys (off-host) | Local keystore on the IRI host, sealed | A secret that must survive restarts and must not be readable through htcondordb. |

**htcondordb is required.** Every deployment's schedd host runs htcondordb in ScheddSync mode, as APs already do. On a CE it mirrors the CE schedd's queue and history; that is unverified and is a first test (section 6.2).

- The mirror lags the schedd by seconds. Client polling tolerates that; the idempotency guard does not, so it reads the live queue from the schedd and only history from the mirror.
- htcondordb follows the schedd's job queue log. A submit is a durable commit and appears within a fraction of a second, but a status change is not: the schedd writes it out within `SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY` seconds (default 5). Every deployment's schedd should set `SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1`, so a job's or task's new state reaches the mirror within about a second. The tasks backend still reads an unfinished task from the schedd.
- The `iri_*` tables are owned by the server's identity (`condor` co-located, `htcondor-iri` off-host) with htcondordb's per-table owner knobs, `HTCONDORDB_TABLE_IRI_INCIDENTS_OWNER = condor@<domain>`, `HTCONDORDB_TABLE_IRI_EVENTS_OWNER = condor@<domain>` and likewise for the others. Every other session is refused writes; reads are unchanged. Ownership only restricts: the server's identity still needs `WRITE` through `ALLOW_WRITE`. Without the owner knobs, any peer at `WRITE` could create, write or drop these tables, including the incidents shown on the public status page.
- Secrets never go in htcondordb. Its encryption at rest covers stored data; a peer with `READ` access to a table gets its values back decrypted.

**Encryption.** The only secrets htcondor-iri keeps are the SciTokens issuer's private keys, which exist only off-host (section 3.7). They live in a small JSON file, `issuer.json` in `IRI_STATE_DIR`, on the IRI host, sealed with the envelope scheme golang-htcondor already uses:

- a random master key, wrapped once with each signing key `LoadSigningKeys` finds in the server's HTCondor configuration, one `master_keys` entry per signing key. Off-host, that is the IRI host's own `SEC_PASSWORD_DIRECTORY`, not a copy of the AP's or CE's;
- issuer keys sealed under `crypt.Subkey(master, "htcondor-iri scitokens issuer")`.

A writer (the server creating its first key, `issuer init` or `issuer rotate`) holds an exclusive lock on `issuer.json.lock` and renames a complete new file into place, so readers never see a partial file.

Issuer keys: `IRI_ISSUER_ALGORITHM` signs (default RS256, RSA-3072 keys). `IRI_ISSUER_STANDBY_ALGORITHMS` (default `RS256, ML-DSA-44`) are kept and published in the JWKS without signing, so switching the signing algorithm to one of them takes effect at the next start with no lead time. Keys of an algorithm in neither are not published and never sign, so removing an algorithm from both knobs withdraws its keys at the next start. Supported: RS256, ES256 (P-256), and ML-DSA-44, ML-DSA-65, ML-DSA-87 (RFC 9964: AKP keys, pure ML-DSA, empty context). scitokens-cpp releases through 1.4.1 verify RS256 and ES256; its master branch adds ML-DSA with OpenSSL 3.5 or later. Verifiers parse only the JWK whose `kid` the token names, so a JWKS that also holds keys they cannot use does not affect them. The server refuses to sign with an algorithm the HTCondor client library it is built with cannot present (cedar v0.7.25 presents RS256 and ES256 only).

Any one signing key recovers the master, and a newly added signing key gets its own wrapping without re-encrypting anything. A master that no available key can open is an error, and the server refuses to start; it never generates a replacement. With no signing keys the server refuses to start: co-located it needs them to mint IDTOKENs, and off-host to seal the issuer key.

Incidents and events are public through `status`, so they are not encrypted.

### 3.6 CLI

One binary:

```
htcondor-iri serve                      # the HTTP service
htcondor-iri config check               # validate IRI_* knobs, print resources and their ids
htcondor-iri incident open|update|resolve|list
htcondor-iri event add|list
htcondor-iri mode show|normal|read-only|maintenance
htcondor-iri resource list|status|clear|rename
htcondor-iri issuer list|rotate         # off-host: issuer keys, published in the JWKS
htcondor-iri fsop <op>                  # run by task jobs; not for interactive use
```

The incident, event, mode and resource subcommands run the admin operations (`internal/admin`) against the htcondordb tables over dbrpc, authenticated as the `htcondor-iri` identity that owns them. `issuer` writes the local keystore. `config check` also warns about filesystem roots that `os.Root` cannot confine (section 4.9).

### 3.7 Deployment topologies

`IRI_TOPOLOGY` selects one of two topologies. The API, the task jobs and the state layout are the same in both; what differs is how the server reaches the schedd's host.

**Co-located (`COLOCATED`, the default).** The server runs on the AP or CE host, started by the same `condor_master` as the schedd:

```
DAEMON_LIST = $(DAEMON_LIST) IRI
DC_DAEMON_LIST = +IRI
IRI = /usr/sbin/htcondor-iri
IRI_ARGS = serve
```

- It is a DaemonCore daemon built on golang-htcondor's `daemon` package (subsystem `IRI`): a command socket handed over by the master through the shared port, `DC_SET_READY` and keepalives, `condor_off`/`condor_on`/`condor_restart -daemon IRI`, `condor_reconfig` applied live except for the settings that need a restart, a collector ad (`MyType = "IRI"`), and an audit journal served over `AUDIT_READ`. With `condor_master` its standard error is `/dev/null`, so it logs to `IRI_LOG`.
- It runs as HTCondor's daemons do. Started as root, it reads the signing key, the TLS key pair and the web client secret and binds its sockets; then the `daemon` package (golang-htcondor's droppriv) makes `IRI_SERVICE_USER`, `condor`, the effective user and group and keeps root as the saved user id, and a thread raises itself to root only to read a root-only credential (droppriv's OpenAsRoot). Its log and audit journal are in `$(LOG)`, as the other daemons' are.
- It reads the schedd's own configuration. On a CE the CE's `condor_master` starts it and the knobs go in `/etc/condor-ce/config.d/`.
- Acting as the user: IDTOKENs signed with the host's own signing key (section 4.2). The server already runs with the host's privileges, so this adds no trust.
- CE route checks run `condor_ce_job_router_info` directly, and `account/slurm` runs `sacctmgr` and `sshare` directly.
- Filesystem resource status comes from a `stat` of each root.

**Off-host (`REMOTE`).** The server runs on its own host (a VM, or Kubernetes, as ap2001-api does) under systemd or a container runtime, with its own HTCondor configuration that names the target schedd (`IRI_SCHEDD_NAME`, plus `COLLECTOR_HOST`, or `IRI_SCHEDD_ADDRESS`).

- Acting as the user: SciTokens in both modes (section 4.2). The AP or CE trusts the server through one mapfile line scoped to the server's issuer, and no signing key leaves the AP or CE.
- The envelope's key-encryption keys come from the IRI host's own `SEC_PASSWORD_DIRECTORY` (section 3.5).
- Anything that needs the schedd host runs there as a task job, as the calling user:
  - CE route check: a task job running `condor_ce_job_router_info -match-jobs` on the would-be job ad, before every submit. This adds one task's latency to each submit.
  - `account/slurm`: a task job running `sacctmgr` and `sshare`, cached per user for 5 minutes.
- Filesystem resource status comes from the outcome of recent tasks on each root.
- AP mode still submits without spooling, so job paths name files on the AP. A schedd accepting such a job from a remote client is unverified, and is one of the first M1 tests.
- `FS` authentication only works within one host, so the server can never be mistaken for its own OS user.

## 4. Behavior

### 4.1 Resources

| Mode | Resources advertised |
|---|---|
| AP | One `compute` resource (the pool behind the AP). One `filesystem` resource per configured root. Optionally a `service:dtn` resource for Pelican (section 4.8). |
| CE | One `compute` resource per configured batch queue that a CE route serves. One `filesystem` resource per configured root on the CE host's mounts. |

### 4.2 Identity

**Inbound.** Every authenticated request carries a bearer JWT. Two `Authenticator` types:

- `amsc_keycard`, following the reference implementation:
  - check the signature against the issuer's JWKS, plus `iss`, an exact `aud` match and `exp`;
  - require `sub` and `amsc_project_context`;
  - refuse a token whose `(iss, jti)` is listed in the AmSC revocation DNSBL (`revoked.americansciencecloud.org`);
  - optionally call the AmSC userinfo endpoint.

  `amsc_project_context` maps to a local user through a facility-maintained file. An entry may restrict a project to specific `sub` values. With `MAPPING_URL`, a project the file does not list goes to the mapping service described under `oidc`, which is always sent `amsc_project_context`; a `sub` an entry does not allow is refused without asking. Otherwise no entry means `401`.
- `oidc`: any OIDC issuer (CILogon first), with `(iss, sub)` mapped to a local user by an HTCondor-syntax mapfile, a site's HTTPS mapping service (`MAPPING_URL`), or both, the mapfile first. The service receives the verified `iss`, `sub` and configured claims, never the token, and answers `{"user": "<name>"}` or `{"user": null}`; answers are cached, and any failure refuses the caller. It maps identities only: projects still come from `IRI_ACCOUNT_SOURCE`.

Both refuse `alg: none` and symmetric algorithms, and both refuse a token that maps to no local user.

**Outbound to the schedd.** The server authenticates to the schedd as the mapped user. Job `Owner` and every queue permission check then come from HTCondor itself, not from the server. The credential depends on the topology (section 3.7).

- **Co-located: IDTOKENs.** Mint a short-lived IDTOKEN signed with the host's signing key, `sub = <user>@<UID_DOMAIN>`, and remove `FS` from the client's authentication methods. This is what htcondor-api does. With `FS` offered, a same-host schedd that lists `FS` first authenticates the server's own OS user and ignores the token.
  - AP: nothing to configure.
  - CE: the CE schedd's defaults allow `FS, SCITOKENS, SSL` for `WRITE`, with no `IDTOKENS`. The package ships a disabled drop-in for `/etc/condor-ce/config.d/` that the admin enables: `SCHEDD.SEC_WRITE_AUTHENTICATION_METHODS = $(SCHEDD.SEC_WRITE_AUTHENTICATION_METHODS), IDTOKENS`, and the same for `READ`.
- **Off-host: SciTokens.** The server acts as a SciTokens issuer:
  - it mints short-lived tokens with its own key (`aud` = the target schedd's host, scope `condor:/READ condor:/WRITE`);
  - it publishes the issuer metadata and JWKS over its own HTTPS listener;
  - it offers only `SCITOKENS`.

  The AP or CE admin adds one line to the schedd host's mapfile, for example `SCITOKENS ^https://iri\.example\.edu/issuer,([A-Za-z_][A-Za-z0-9_.-]*)$ \1` (with the default `CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS = false` the name field is a bare regex, so it takes no `/…/` delimiters). `htcondor-iri issuer schedd-config` prints this line and the rest of the schedd's configuration: `CERTIFICATE_MAPFILE`, the audience in `SCITOKENS_SERVER_AUDIENCE`, a host certificate so the SCITOKENS handshake can run, and the IRI server's CA in the system trust store, because the SciTokens library fetches keys over HTTPS only. Deleting that line revokes the server. Copying the AP's or CE's signing key to the IRI host would make that host as trusted as the whole pool; the mapfile line trusts it only to act as the users it names. On an AP, the schedd must accept `SCITOKENS` for `READ` and `WRITE`.

**No filesystem access in the server.** All user-file work runs in task jobs (section 4.9), which the schedd starts as the user. Co-located, the server reads the host's signing key, its TLS key and opens its log as root, then permanently becomes the `htcondor-iri` user (real, effective and saved ids; `IRI_DROP_PRIVILEGES = false` keeps root). Unlike htcondor-api's `droppriv`, it keeps no way back to root; a rotated signing key takes effect on restart. Off-host it needs no root.

### 4.3 JobSpec → HTCondor

Every `JobSpec` field is either translated, accepted and ignored with a note in `JobStatus.meta_data`, or refused. A refusal is `501` when the deployment cannot do it at all, and `422` when the value is wrong. Either way the response names the field.

| Field | AP mode | CE mode |
|---|---|---|
| `executable` | Absolute path: `transfer_executable = false` (the path is on the execute node). Relative path: resolved against `directory` on the AP, then transferred. | Absolute path on the batch node. |
| `arguments` | `arguments`, V2 quoting. | Same. |
| `directory` | `initialdir`. Must lie under a filesystem root. Relative paths resolve against it. | Same, on the CE host's shared filesystem. |
| `stdin_path`, `stdout_path`, `stderr_path` | `input`, `output`, `error`. Relative paths resolve against `directory`. Must lie under a filesystem root. | Same. |
| `environment` | `environment`. | Same. |
| `inherit_environment` (default `true`) | Accepted. An API call has no submitting environment, so the job gets the execute node's default environment (`getenv` is never set). | Same. |
| `name` | `JobBatchName`. | Same. |
| `container.image` | `container_image` (container universe). `volume_mounts` → `501`. | `501` in M2; Apptainer through the wrapper later (section 8). |
| `pre_launch`, `post_launch`, `launcher` | Generated wrapper script. `launcher` → `501` (single node). | Generated wrapper script: `cd` to `directory`, `pre_launch`, then `<launcher> <executable> <arguments>`, then `post_launch`. BLAHP runs the job in a temporary `<initialdir>/home_bl_<id>` that is deleted at exit, so without the `cd` (or `blah_run_in_workdir = yes`) files written to relative paths are lost. |
| `resources.node_count` | `1` or absent. Anything else → `501`. | `HostNumber` on the source job; BLAHP emits `-N`. Needs the CE route change (section 4.6); without it, `node_count > 1` → `501`. |
| `process_count`, `processes_per_node`, `cpu_cores_per_process` | `request_cpus` = cores per node. | `xcount` = **total** cores across all nodes (BLAHP emits `-n <xcount> -N <hosts>`). |
| `gpu_cores_per_process` | `request_gpus`. | `RequestGPUs`, passed through unchanged by today's routes; Slurm's `--gres` is per node. |
| `memory` (bytes) | `request_memory` in MiB, rounded up. | `maxMemory` in MiB, rounded up. Slurm's `--mem` is per node. |
| `exclusive_node_use` (default `true`) | Ignored by default (`IRI_AP_EXCLUSIVE = ignore`). `whole_machine` or `reject` are configurable. | `WantWholeNode` (`IRI_CE_EXCLUSIVE = honor` by default). |
| `attributes.duration` | `allowed_execute_duration`. | `BatchRuntime` (seconds). |
| `attributes.queue_name` | Accepted when it equals a configured name (default `default`). Otherwise `422`. | `queue` → `BatchQueue`. Must name a configured queue. |
| `attributes.account` | The configured accounting attribute (`ProjectName` or `AccountingGroup`). Must be one of the caller's projects from `account` (with `IRI_ACCOUNT_SOURCE = none`, the project the token names), compared without case; otherwise `422`. | `BatchProject`, passed through unchanged by today's routes (`sbatch -A`). |
| `attributes.reservation_id` | `501` in M1. | `501` in M2. |
| `attributes.custom_attributes` | Allow-listed keys only, each mapped to a job attribute by configuration. Unknown key → `422`. | Same. (The router drops `remote_*` attributes from source jobs, so they cannot be passed this way.) |

Every submitted job also gets:
- `IriJob = true`;
- the `JobSpec` as JSON in `IriJobSpec`;
- a SHA-256 of the canonical request body in `IriRequestHash`;
- the idempotency key, if any, in `IdempotencyKey`.

**Submit path.** AP mode uses golang-htcondor's local `Submit`, not `SubmitRemote`. `initialdir`, `output` and `error` then name files on the AP, and the shadow writes them as the job's owner, exactly as with `condor_submit`. This is what lets a client download `stdout_path` through `filesystem` after the job ends, which is the toolkit's normal flow.

In CE mode, local submission with paths on the shared filesystem has not been tried. If BLAHP does not deliver output to those paths, the fallback is remote submission with spooling, followed by a task job (section 4.9) that copies the spooled output to the requested paths as the user. Section 6.2 tests this first.

### 4.4 Job state

| HTCondor | IRI `state` | Notes |
|---|---|---|
| Idle (1) | `queued` | |
| Held (5), `HoldReasonCode` 16 (spooling input) | `queued` | Transient on every remote submit. |
| Held (5), any other code | `held` | `message` = `HoldReason`. |
| Running (2), Transferring output (6) | `active` | |
| Suspended (7) | `active` | `meta_data.suspended = true`. |
| Removed (3) | `canceled` | |
| Completed (4), `ExitCode == 0` | `completed` | `exit_code` = 0. |
| Completed (4), `ExitCode != 0` or `ExitBySignal` | `failed` | `exit_code`, or `meta_data.signal`. |

`time` is `EnteredCurrentStatus`. `meta_data` carries the cluster and proc ids, the schedd name, `HoldReasonCode` and `HoldReasonSubCode`, and in CE mode the batch system job id from the routed job.

- **Job id:** `<cluster>.<proc>`, unique within one deployment's schedd.
- **Lookup:** a job is read from the htcondordb mirror, which holds both the queue and the history, so a finished job stays visible after it leaves the queue. A job submitted in the last few seconds that the mirror has not yet seen is read from the schedd.
- **Listing:** only jobs with `IriJob = true` owned by the caller. A user's own `condor_submit` jobs, task jobs and a CE's pilot jobs never appear.

Status, listing and history reads go to the htcondordb mirror, not the schedd, so clients polling every few seconds put no load on the schedd.

### 4.5 Update and cancel

- Cancel: `condor_rm` semantics, as the user.
- Update: only while the job is `queued`. Allowed fields: `duration`, `memory`, the CPU counts, and `queue_name` in CE mode. Applied with qedit, as the user. Anything else returns `409` if the job is no longer queued, or `501` for an unsupported field.

### 4.6 CE mode specifics

- **Route check at submit.** A source job that matches no route sits idle forever. Before submitting, the server runs `condor_ce_job_router_info -match-jobs` on the would-be job ad and refuses with `422` if no route matches. Co-located it runs the command directly; off-host it runs it as a task job on the CE (section 3.7).
- **Route check input.** The ad passed to `condor_ce_job_router_info -match-jobs -diagnostic -jobads <ad>` must have `Owner` set; without `-diagnostic` the tool prints nothing useful. The route name and match count are parsed from its `Found candidate job src=…,route=…` and `<n> candidate jobs found` lines.
- **Source and routed jobs.** For BLAHP routes the CE queue holds both, linked by `RoutedToJobId`/`RoutedFromJobId`, and the routed job's `GridJobId` carries the batch job id. Reads use only source jobs (`RoutedFromJobId` undefined) and take the batch job id from the routed copy. For HTCondor routes the routed job lives in the pool's schedd, which the CE's mirror does not see; state comes from the source job alone.
- **Route change in htcondor-ce.** The default routes already pass `BatchProject` and `RequestGPUs` through to BLAHP. They force `HostNumber = 1` on every job. The htcondor-ce change sets `HostNumber = 1` only when the source job does not set it, so a source job's `HostNumber` reaches `sbatch -N`. Routed ads and batch scripts for jobs without `HostNumber` are unchanged.
- **Local universe for task jobs.** The CE ships `START_LOCAL_UNIVERSE = false`. The CE admin enables it for task jobs only, the way managed-fork setups once allowed only `GridMonitorJob`. `IriTask` is an ordinary job attribute that any submit can set, so the expression also pins the program to the installed `htcondor-iri` (the value of `IRI_TASK_EXECUTABLE`) and its arguments to `fsop <op>`. The starter runs `Arguments` in preference to `Args`, so `Arguments` must be absent:

  ```
  START_LOCAL_UNIVERSE = TARGET.IriTask =?= true && TARGET.Cmd =?= "/usr/sbin/htcondor-iri" && TARGET.TransferExecutable =?= false && TARGET.Arguments =?= undefined && regexp("^fsop [a-z]+$", TARGET.Args ?: "")
  ```

  The router's hold clauses can apply to an idle local-universe job, so task jobs must start promptly.
- **Identity.** The IDTOKEN subject is `<user>@<CE UID_DOMAIN>`.
- **Accounting data.** `account/slurm` reads associations with `sacctmgr show assoc` and usage with `sshare`, directly when co-located and as a task job off-host. An association gets an allocation entry only when its Slurm limit is expressed in node TRES minutes, converted to node-hours. Other associations are listed as projects without allocations.

### 4.7 Status, facility, account in AP mode

- `facility` and `sites` come from the `IRI_FACILITY_*` and `IRI_SITE_*` knobs.
- `status/resources`: the compute resource's status is derived from the schedd's ad and its collector (schedd reachable, pool has slots). Filesystem resources are up when their root is mounted (co-located) or when recent tasks on the root succeed (off-host).
- Incidents and events come from htcondordb (`htcondor-iri incident ...`), plus one generated incident while the schedd is unreachable.
- `account/htcondor`: a user's projects are the ones the administrator's project map lists for the local user (`IRI_ACCOUNT_PROJECT_MAP`), plus the project the token names. The map has the format of HTCondor's `CLASSAD_USER_MAPFILE_<name>`, one `* <user> <project>,<project>` line per user, so it can be the same file the schedd's `userMap()` reads. A value of `IRI_ACCOUNT_ATTRIBUTE` that a user sets on their own jobs never makes a project theirs: users set that attribute at submit and with `condor_qedit`. Without a map, the token's project is a user's only one; with `IRI_ACCOUNT_SOURCE = none`, likewise.
- Usage is aggregated from the history in htcondordb over the jobs whose `IRI_ACCOUNT_ATTRIBUTE` is the project, whoever submitted them, so a project's usage includes jobs other users labelled with it unless the AP holds the attribute to the submitter's projects. Recommended on the AP, with the same map (the token projects users charge must be listed in it too, or IRI submissions naming them are refused):

  ```
  SCHEDD_CLASSAD_USER_MAP_NAMES = $(SCHEDD_CLASSAD_USER_MAP_NAMES) Projects
  CLASSAD_USER_MAPFILE_Projects = /etc/condor/projects.map
  SUBMIT_REQUIREMENT_NAMES = $(SUBMIT_REQUIREMENT_NAMES) Project
  SUBMIT_REQUIREMENT_Project = TARGET.ProjectName is undefined || stringListIMember(TARGET.ProjectName, userMap("Projects", TARGET.Owner))
  SUBMIT_REQUIREMENT_Project_REASON = "ProjectName is not one of your projects"
  PROTECTED_JOB_ATTRS = $(PROTECTED_JOB_ATTRS) ProjectName
  ```

  The requirement checks each submission; `PROTECTED_JOB_ATTRS` stops `condor_qedit` from changing the attribute on a submitted job.
- An allocation is published only for a project with one in the `iri_allocations` table ([allocations](allocations.md)): HTCondor uses fair share, and an `AllocationEntry` requires a numeric limit in node-hours or bytes.

The `status` group is public. It reports resource state only and never names users, projects or jobs.

### 4.8 Storage and Pelican

- `storage/locations` lists the filesystem roots.
- `storage/access-endpoints` stays empty in M1. `AccessProtocol` has no value for Pelican's HTTPS access, and calling it `xrootd` would mislead clients.
- A Pelican federation can be advertised as a `service:dtn` resource with `transfer_protocols: [urn:doe-iri:service:transfer-protocol:https]` and its federation URL as a `transfer_endpoints` entry. `dtn_technology` is left out until a `pelican` value exists.
- An RFC to the IRI subcommittee proposes `https` in `AccessProtocol` and `pelican` in `dtn-technology`.

### 4.9 Filesystem tasks as HTCondor jobs

Each filesystem operation is one local-universe job:

1. The server validates the request and submits, as the user and with `SubmitRemote`, a local-universe job:
   - `executable` = the installed `htcondor-iri`, with `transfer_executable = false` and arguments `fsop <op>`;
   - the request as a spooled input file (`request.json`), plus the content for `upload`;
   - `transfer_output_files = result.json`, so the result lands in the job's spool;
   - `IriTask = true`, `IriTaskOp`, `IriResource`, and `LeaveJobInQueue` until the result is read or for 1 day. Once the server has read the result it sets `LeaveJobInQueue = false`; the job then leaves on the schedd's next periodic pass with history status 4. (golang-htcondor's sandbox fetch closes before the schedd's final acknowledgement, so `StageOutFinish` is never set and cannot be used.)
2. The server asks the schedd to reschedule, so the job starts without waiting for the next `SCHEDD_INTERVAL`.
3. The task id is `<cluster>.<proc>`.
4. `GET /task/{id}`: the job's state gives the task status. Once complete, the server fetches `result.json` from the spool over cedar, as the user.
5. `DELETE /task/{id}`: removes the job and its spool.
6. `GET /task`: the caller's `IriTask` jobs, from the queue and then from history.

`fsop` runs as the user on the schedd host, which is where the filesystem roots are mounted on an AP and on a CE. It opens the configured root with `os.Root` and performs the operation beneath it:

- `os.Root` refuses `..` and symlinks that leave the root, and absolute symlinks. It does not use `openat2`, and it does not stop bind mounts or `/proc` paths inside a root. `config check` refuses a root of `/` and warns about roots containing `/proc` or bind mounts.
- The kernel enforces permissions, because the process is the user. The root is a policy line; the uid is the security boundary.
- `os.Root.Chmod` can act on a symlink swapped in during the call. Because the caller is the user, this changes only files the user may already change.
- `chown` → `501`.
- `compress` and `extract` support `tar.gz` and refuse archive members that would land outside the target directory.
- Size limits for `view`, `head`, `tail`, `download` and `upload` are configurable. Larger files are refused with a message pointing at the storage resource. The server fetches a result through a spool download capped at 64 MiB, so configuration refuses a limit whose result could exceed 60 MiB: about 10 MiB for `view`, `head` and `tail` (JSON may write each byte as a six-byte escape) and about 47 MiB for `download` (base64).

What this design buys:
- the server has no filesystem access and needs no privileged helper beyond reading signing keys;
- tasks survive server restarts;
- the schedd's history records every operation;
- per-user schedd limits apply to them.

What it costs:
- start latency: median 1.07 s and p95 1.09 s from submit to result readable (100 tasks, HTCondor 25.0). About 1.0 s of that is a fixed pause in the schedd's spool worker, which applies even when nothing is spooled;
- one history record per operation, tagged `IriTask` so they can be filtered out;
- on a CE, an admin change to allow local universe.

Both first tests passed: a local-universe job's spooled output is fetched over cedar as the user, and the median is under the 2 s threshold. Going below about 1 s would need a path that does not spool, such as running `fsop` from the server through `droppriv` for read-only operations.

### 4.10 Idempotency

htcondor-iri uses golang-htcondor's `webapi/idempotency` guard, the same one htcondor-api uses:

- The key is stored in the `IdempotencyKey` job attribute, scoped to the submitting user.
- A new key is checked against three places, in order: this process's claims, the live queue (read from the schedd), and completed-job history.
- History comes from htcondordb over dbrpc. `IRI_IDEMPOTENCY_HISTORY_WINDOW` bounds the history check, default 86400 seconds; an unbounded scan is too slow to answer a retry.
- The guard always runs in `FULL` mode: a submission whose history check cannot complete is refused.

Mapping the guard's answers to IRI's semantics:

| Guard result | IRI response |
|---|---|
| Key unused; submit succeeds | `200`, `Idempotency-Key-Reply: miss` |
| `DuplicateError` naming a job, whose `IriRequestHash` matches this request | `200` with that job, `Idempotency-Key-Reply: hit` |
| `DuplicateError` naming a job, hash differs | `422` |
| `DuplicateError` for a claim with no job yet (concurrent request) | `409`, `Retry-After: 2` |
| `UnverifiableError` (history check failed under `FULL`) | `503` |

No response is stored anywhere: the job is the record. A server killed between the schedd commit and its reply is covered, because the replay finds the job by its key in the queue.

`PUT` (update) with a key records `IriLastUpdateKey` and `IriLastUpdateHash` on the job. A replay with the same key and body returns `hit`, and the same key with a different body returns `422`.

## 5. Repository and packaging

- Repository: `github.com/bbockelm/htcondor-iri`. Go module, Apache 2.0.
- Layout: `iri/`, `backend/{ap,ce}/`, `tasks/`, `fsop/`, `account/{htcondor,slurm}/`, `auth/{amsc,oidc}/`, `store/`, `cmd/htcondor-iri/`, `spec/` (pinned YAML + overlay), `test/` (section 6).
- `Makefile` targets: `build`, `test`, `lint`, `fmt`, `vet`, `spec` (fetch the pinned spec), `generate`, `conformance` (IRI validator against a running server), `packages`, `clean`.
- Packages: RPM and deb through nfpm. They install the binary, a disabled `config.d` drop-in for each of HTCondor and HTCondor-CE that adds `IRI` to `DAEMON_LIST`, the disabled CE `IDTOKENS` drop-in (section 4.2), and a systemd unit for off-host use.
- Co-located, `condor_master` starts the server; it reads its signing key as root, then runs as `condor` with root saved. Off-host, systemd or a container runtime starts it as `htcondor-iri`.
- A container image for off-host deployments.
- Releases: GitHub Releases; the release workflow runs on `release: published`.

## 6. Testing and verification

The question each layer answers is different, and passing an earlier layer does not imply a later one. Layer 3, unmodified real clients against real daemons, is the release gate.

Rules that apply to every layer:

- **Prove the run happened.** Each suite must report its expected test count. A run with zero tests, only skips, or a missing count is marked invalid, not passed. Pipelines check the test runner's own exit code, never a downstream command's.
- **Watch the intermediaries.** An end-to-end test asserts at every hop it crosses: the IRI response, the schedd's job ad, and in CE mode the routed job and the batch system's record. "The client said completed" alone proves nothing about what ran.
- **Keep production defaults.** Identity tests run with each daemon's shipped authentication configuration (`FS` first). A test that removes `FS` from the daemon to make an assertion work only covers a configuration nobody runs.
- **No sleeps.** Waits poll for a condition with a deadline.

### 6.1 Layer 0: unit and property tests

- **Translation:** a golden test for every row of the table in section 4.3, in both modes, covering the accepted, ignored and refused cases. A refusal must name the field and return the right status code.
- **Property test:** generate `JobSpec` values from the pinned schema (Go fuzzing seeded with schema-valid examples). Translation must never panic, and must produce either a submit description that golang-htcondor's parser accepts or a typed refusal.
- **State mapping:** every (`JobStatus`, `HoldReasonCode`, `ExitCode`, `ExitBySignal`) combination in section 4.4.
- **Authenticators:** expired, not-yet-valid, wrong `iss`, `aud` a superset of ours, `alg: none`, HS256 signed with the public key, an unknown `kid`, a revoked `jti` (stub DNS resolver), an unmapped project, and a `sub` not in `allowed_sub`. Each must be refused.
- **`fsop` confinement:** `..`, absolute symlinks, relative symlinks out of the root, symlink loops, and a directory swapped for a symlink mid-operation, each against every operation. Archive members with `..` or absolute names for `extract`.
- **Envelope:**
  - the master opens with any one configured signing key;
  - adding a signing key adds a wrapping;
  - removing every key that wrapped the master is a startup error, and the master is never replaced;
  - with no signing keys, the server refuses to start in either topology.
- **Idempotency mapping:** each row of the table in section 4.10, with a fake `Lookups`.
- **Mutation testing** on the translation, auth and `fsop` packages. A surviving mutant is a missing test, not noise.

### 6.2 Layer 1: backend integration with real daemons

Docker Compose environments, built in CI, each with two Unix users (`alice`, `bob`):

| Environment | Contents | What it proves |
|---|---|---|
| `ap` | HTCondor mini (central manager + schedd + startd), htcondordb in ScheddSync mode, and `htcondor-iri` in AP mode | AP translation, local submit, output delivery to `stdout_path`, task jobs, mirror reads, idempotency, identity |
| `ce-condor` | htcondor-ce's `entrypoint` development image (a CE routing to a pool in the same container), htcondordb in ScheddSync mode on the CE schedd, and `htcondor-iri` in CE mode | Route check, source/routed job handling, SciTokens mapping, task jobs on a CE |
| `ce-slurm` | An HTCondor-CE with a BLAHP Slurm route, plus single-node Slurm (`slurmctld`, `slurmd`, `munge`) and a shared `/home` | Everything specific to the batch system |

In `ap`, `ce-condor` and `ce-slurm`, `htcondor-iri` runs co-located, started by the schedd host's `condor_master`. Each environment also has a `-remote` variant (`ap-remote`, `ce-condor-remote`, `ce-slurm-remote`) in which `htcondor-iri` runs in its own container with its own HTCondor configuration and signing key, and the schedd host carries only the SciTokens mapfile line.

First tests, before anything is built on them:

- **Task jobs:** a local-universe job submitted with `SubmitRemote` runs as the user, and its `result.json` can be fetched from the spool over cedar. In `ce-condor`, with the `START_LOCAL_UNIVERSE` expression of section 4.6.
- **Task latency:** 100 sequential `ls` tasks. Report the median and p95 from submit to result readable. Compare with the 2 s threshold in section 4.9.
- **CE output delivery (`ce-slurm`):** a locally submitted source job with `output` on the shared `/home` puts its output there. If it doesn't, switch to the fallback in section 4.3.
- **ScheddSync on a CE (`ce-condor`):** htcondordb mirrors the CE schedd's queue and history, including routed jobs, and an IRI job's source and routed ads both appear with the attributes section 4.6 reads.
- **Remote non-spooled submit (`ap-remote`):** the AP's schedd accepts a job submitted from the IRI container without spooling, runs it, and its shadow writes `output` to the AP path.
- **Supervision (`ap`):** `condor_master` starts `htcondor-iri`, restarts it after `kill -9`, `condor_off`/`condor_on -daemon IRI` stop and start it, and it survives `condor_reconfig`'s SIGHUP.

Scenarios, each asserting at every hop:

- **Lifecycle:** submit → `queued` → `active` → `completed` with `exit_code` 0, then a `filesystem` download task for `stdout_path` returns the job's output.
  - Non-zero exit → `failed` with the code.
  - Killed by a signal → `failed`.
  - A job that cannot run, held by HTCondor → `held` with the hold reason.
  - Cancel → `canceled`.
  - A finished job that has left the queue still answers from history.
- **Batch fidelity (`ce-slurm`):** set `blah_debug_save_submit_info` in the BLAHP configuration, which keeps every generated batch script. For each `JobSpec` field that reaches Slurm, assert the exact `#SBATCH` line, then assert the job's record in `sacct` (account, time limit, node count, memory). This proves the field arrived, not just that a job ran.
- **Identity, with shipped auth defaults, in both topologies** (IDTOKENs co-located, SciTokens off-host):
  - alice's job and alice's task jobs have `Owner == alice` in the schedd, and the schedd's `D_COMMAND` log names alice as the authenticated identity of the submit connection.
  - Off-host: with the mapfile line removed, every request fails with an authorization error and nothing is submitted. The server never falls back to another identity.
  - bob gets `404` for alice's jobs and tasks on get, cancel, update and delete, and alice still sees her own. Both directions are asserted, so "everyone sees nothing" cannot pass.
  - A file readable only by alice is unreadable by bob through a `filesystem` task.
  - A task job's process runs with alice's uid (the task records `id -u` in a test-only operation).
- **Refusals:** no matching CE route → `422` at submit, and no job appears in the queue, in both topologies (off-host, the route check runs as a task job). An unknown custom attribute → `422`. `node_count: 2` in AP mode → `501`.
- **Idempotency:**
  - the same key and body twice → one job, the second response carries `hit`;
  - the same key with a different body → `422`;
  - two concurrent requests with one key → one job and one `409`;
  - the server is killed after the schedd commit and before its reply → a replay returns the job with `hit` and nothing is submitted twice;
  - the key of a job that has left the queue → `hit`, from the history in htcondordb;
  - htcondordb stopped → keyed submissions are refused with `503`, unkeyed ones still succeed.
- **Resilience:** restart the schedd while jobs and tasks are running. Status reads keep answering (from cache, then from the schedd), and no job or task changes state spuriously. Restart the server; pending tasks complete and stay readable.
- **Load:** 200 simulated clients polling job and task status every 5 s for 10 minutes. Assert from the schedd's log that it receives no job queries from htcondor-iri beyond submits and the guard's queue checks.
- **Mirror lag:** a status read immediately after submit returns the new job (from the schedd fallback), never `404`.

### 6.3 Layer 2: contract conformance

Run against the Layer 1 environments, so contract tests hit real backends:

- **IRI validator.** `verification/site-validation.py` runs three steps: spec compliance against the official schema, validation against our own served schema, and validation against the official schema. It exits 0 whatever it finds, so the gate reads its output files. The gate:
  - the compliance JSON lists exactly our declared-unimplemented operations as missing, and nothing else;
  - the official-schema run has zero failures and a positive test count.

  The second step on its own only shows our server agrees with itself. The third step is the one that matters.
- **Unimplemented operations:** each one we drop from the served document still answers `501`, not `404`.
- **Relations:** `validate-operation-relations.py` passes on our served document, and every operation link our resources advertise has one `x-iri-relation` binding.
- **Schemathesis, stateful and negative,** against the official schema, with real backends. Generated garbage `JobSpec` values must come back `4xx`, never `5xx`, and no generated request may create a job without a `2xx`. Gate: zero `5xx` responses.

### 6.4 Layer 3: unmodified real clients

The release gate. Clients are installed from their published versions and pinned in a lock file. Only configuration is ours.

- **AmSC toolkit, its own integration test.** Run `tests/test_iri_integration.py` from `iri-facility-api-toolkit` at a pinned commit (currently `6d37760f8fca14e27e2e9dae7d4327cc2d218924`). A `credentials.yml` profile (`client_type: AMSC_IRI`, our base URL, a test token) is selected with `IRI_TEST_PROFILES`. Our profile name is not in its `PROFILE_CONFIGS`, so the test uses its default settings: account `interactive`, directory `/tmp`, relative `stdout_path`, `exclusive_node_use: False`. The test deployments configure `/tmp` as a filesystem root and map project `interactive` for the test user.

  This one run covers version probing at `/api/v2/openapi.json`, discovery, submit, waiting, stdout download through `filesystem` tasks, and cleanup.
- **Generated client, every operation.** A script that calls all 48 operations through `amsc-iri-v2`, at the version the toolkit pins and at the latest release. Strict model parsing catches differences between the spec the client was generated from and the one we serve.
- **Example scripts.** `genesis_hackathon/01_get_resources.py` through `10_get_allocations.py`, unmodified, with a `config_htcondor.py` added alongside the existing per-facility configs. These are how people try IRI for the first time.
- **Notebooks.** `iri/compute-jobs-v2.ipynb` and `iri/filesystem-v2.ipynb`, executed headless with parameters injected. Skip them if they cannot be parameterized without edits.
- **Differential run against the reference implementation.** The Python reference implementation with `iri-facility-api-demo-adapter` runs in the same Compose project. Every Layer 3 client runs against both. A normalizer reduces each response to its shape: status code, key set, value types, and headers such as `Idempotency-Key-Reply`. The test diffs the shapes. Each difference is triaged as our bug, an upstream bug (reported to doe-iri), or an intentional difference recorded in `test/differences.md`. An untriaged difference fails the run.
- **Matrix:** {`ap`, `ce-condor`, `ce-slurm`} × {co-located, off-host} × {pinned clients, latest clients} × {pinned spec}. When the spec pin moves, the matrix also runs the previous pin's clients. Clients upgrade on their own schedule, so a spec move must not break the client versions people actually have installed.
- **Evidence gate:** each client run must show the expected passed count and the server's access log must contain the run's requests. Otherwise the run is invalid.

Test tokens come from a local issuer that mints Keycard-shaped JWTs (`sub`, `amsc_project_context`, `jti`, our `aud`) and from a local DNS zone acting as the revocation list. This tests our checks, not AmSC's real token contents. Layer 4 covers those.

### 6.5 Layer 4: live deployments with real identity

Layers 0–3 cannot show:

- that real AmSC Keycards carry the claims we expect;
- that a real site's Slurm policies, accounts and filesystems behave like the containers;
- that the AmSC gateway and registry work with us.

So:

- **Staging deployments:** one co-located on a development AP, and one off-host in front of a CE that feeds a real Slurm cluster at a cooperating site. Nightly: the Layer 3 suite with real AmSC tokens (a service user's PAT) and a CILogon token. Results are published per run.
- **AmSC onboarding:** register an audience for each staging deployment with AmSC, then get them listed in the AmSC IRO facility registry and behind the RIG.
- **The final real-client test:** `amscrot` with `Client(discover_endpoints=True)` and with an `AMSC_RIG` profile discovers our facility on its own, submits a job, and retrieves its output. Nothing in that path is configured by us on the client side.
- **IRI subcommittee validation:** ask to be added to the subcommittee's validation runs (`verification/test_results`), so our results sit beside the other facilities'.

### 6.6 What each layer can and cannot show

| Layer | Shows | Does not show |
|---|---|---|
| 0 | Translation, mapping, auth, confinement and envelope logic are right in isolation | That HTCondor or Slurm accept the result |
| 1 | Real daemons run what we submit, as the right user, with the right batch options | That responses match the IRI contract |
| 2 | Responses match the official contract | That real clients' assumptions hold (paths, polling, task decoding) |
| 3 | Published clients work end to end, and we agree with the reference implementation on shape | Real tokens, real sites, the AmSC gateway |
| 4 | It works in the deployed ecosystem | Nothing further; this is the acceptance test |

## 7. Milestones

| Milestone | Scope | Exit criterion |
|---|---|---|
| M0 | Repo, Makefile, spec pin and code generation, served OpenAPI with overlay, `IRI_*` config and `config check`, `facility` and `status`, incident and event tables in htcondordb with the CLI | Validator compliance run: only declared-unimplemented operations missing |
| M1 | AP mode, co-located: the first tests in section 6.2 (task jobs, task latency, remote non-spooled submit, supervision), then compute, filesystem tasks, `oidc` and `amsc_keycard` auth, idempotency, mirror reads | Layers 0–3 green on `ap` |
| M2 | CE mode, co-located, on `ce-condor` then `ce-slurm`: ScheddSync on a CE first, `IDTOKENS` drop-in, route check, CE output-delivery test, htcondor-ce route PR | Layers 0–3 green on both CE environments |
| M3 | Off-host: SciTokens issuer, keystore with envelope (upstream: export the golang-htcondor master-key helpers), route check and Slurm accounting as task jobs | Layers 0–3 green on the three `-remote` environments |
| M4 | `account/htcondor` and `account/slurm`, update, write filesystem operations | Full Layer 1 scenario list green in both topologies |
| M5 | Staging deployments, AmSC onboarding, RIG listing | Layer 4 nightly green for two weeks |

## 8. Open questions

1. **AmSC onboarding:** who registers a facility audience, what the RIG requires of a facility, and whether a university CE can be listed.
2. **AP-mode defaults:** `exclusive_node_use` and `inherit_environment` default to `true` in the spec. The proposal ignores both in AP mode. The alternative is refusing jobs that don't set them to `false`, which breaks the example scripts.
3. **Task jobs:** whether the measured latency is acceptable, whether CE admins will enable local universe for `IriTask` jobs, and whether one history record per filesystem operation is acceptable on busy APs.
4. **Containers in CE mode:** Apptainer through the wrapper script depends on each site.
5. **Job id stability:** `<cluster>.<proc>` repeats if a schedd's job queue is wiped. Adding the queue's creation time to the id would fix that at the cost of longer ids.
6. **Spec tracking:** how often to move the pin, and whether to follow `docs/` head or only tagged spec versions.
7. **Resource profile attributes:** the v2 profiles allow many type-specific attributes. Which ones get `IRI_*` knobs, and whether the rest need a structured value.
8. **Pelican vocabulary:** the RFC for `https` in `AccessProtocol` and `pelican` in `dtn-technology`.
9. **Usage without allocations:** whether to propose an IRI extension that reports usage for fair-share projects, or a core-hours unit.
10. **Topology prerequisites:** whether APs accept `SCITOKENS` for schedd `READ` and `WRITE` by default (needed off-host), and whether CE admins will enable the `IDTOKENS` drop-in (needed co-located on a CE).
