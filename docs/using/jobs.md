# Jobs

A job is a JobSpec submitted to a compute resource. On an Access Point it runs in the HTCondor pool; on an HTCondor-CE it runs in the site's batch system. Either way it is an HTCondor job owned by your local account.

The examples use the variables from [Client tools](clients.md#curl) and the compute resource's id:

```sh
COMPUTE=$(curl -s $API/compute/resources | jq -r '.[0].id')
```

## Submit

```sh
curl -s -X POST "$API/compute/job/$COMPUTE" \
    -H "$AUTH" -H 'Content-Type: application/json' \
    -H "Idempotency-Key: $(uuidgen)" \
    -d '{
      "name": "hello",
      "executable": "/bin/bash",
      "arguments": ["-lc", "hostname; date"],
      "directory": "/home/alice/iri",
      "stdout_path": "hello.out",
      "stderr_path": "hello.err",
      "resources": {"cpu_cores_per_process": 1, "memory": 1073741824, "exclusive_node_use": false},
      "attributes": {"duration": 600, "account": "physics-lab"}
    }'
```

```json
{
  "_links": {
    "self": {
      "href": "https://iri.example.org/api/v2/compute/status/8f0b46ed-fd21-550d-8412-c5d083384c7d/1234.0",
      "profile": "https://iri.science/profiles/compute/job",
      "type": "application/hal+json"
    }
  },
  "id": "1234.0",
  "status": {
    "message": "Submitted",
    "meta_data": {
      "cluster_id": 1234,
      "proc_id": 0,
      "schedd": "ap.example.org"
    },
    "state": "queued",
    "time": 1797101227
  }
}
```

The answer is the job, with its `id` (`<cluster>.<proc>`, such as `1234.0`) and `status.state` `queued`.

- `directory` must lie under a filesystem resource's root. Without it, a deployment on the schedd's host starts the job in your home directory, when that lies under a root.
- `stdout_path`, `stderr_path` and `stdin_path` are files on the schedd's host. Relative paths are relative to `directory`, and every path must lie under a filesystem resource's root. When the job ends, its output is in those files, written by your account; read them with a filesystem [`download`](filesystem.md#download) task.
- On an AP, `attributes.account` must be one of your projects (`GET /account/projects`), compared without regard to case. On a CE it is passed to the batch system as the account to charge.
- `attributes.queue_name` must be one the deployment accepts; on an AP the default is `default` alone, and an absent `queue_name` is always accepted.
- Send `Idempotency-Key` with a fresh UUID so that a retry after a lost answer does not submit twice. See [Limits and errors](errors.md#idempotency-key).

## Status

```sh
curl -s -H "$AUTH" "$API/compute/status/$COMPUTE/1234.0"
```

```json
{
  "_links": {
    "self": {
      "href": "https://iri.example.org/api/v2/compute/status/8f0b46ed-fd21-550d-8412-c5d083384c7d/1234.0",
      "profile": "https://iri.science/profiles/compute/job",
      "type": "application/hal+json"
    }
  },
  "id": "1234.0",
  "status": {
    "exit_code": 0,
    "message": "Exited with code 0",
    "meta_data": {
      "cluster_id": 1234,
      "proc_id": 0,
      "schedd": "ap.example.org"
    },
    "state": "completed",
    "time": 1797101232
  }
}
```

| `state` | HTCondor job |
|---|---|
| `queued` | Idle, or briefly held while the server finishes the submission |
| `held` | Held; `message` is the hold reason |
| `active` | Running or transferring output; `meta_data.suspended` is `true` while suspended |
| `completed` | Exited with code 0 |
| `failed` | Exited with another code (`exit_code`), or killed by a signal (`meta_data.signal`) |
| `canceled` | Removed |

`time` is when the job entered its state. `meta_data` holds the HTCondor `cluster_id` and `proc_id`, the `schedd`, the hold reason codes while held, and `notes`: the JobSpec fields the deployment accepted but does not act on. On a CE it also holds the routed job (`routed_job_id`, `route`) and the batch system's job id (`batch_system`, `batch_job_id`).

A finished job still answers for `IRI_JOB_RECENT_WINDOW` seconds (one day unless the facility changes it). After that, ask with `?historical=true`:

```sh
curl -s -H "$AUTH" "$API/compute/status/$COMPUTE/1234.0?historical=true"
```

## List

`POST /compute/status/{resource_id}` lists your jobs submitted through the API (not jobs you submitted with `condor_submit`). The body is optional and filters by `state` (a state or a list of states) and `name`:

```sh
curl -s -X POST -H "$AUTH" -H 'Content-Type: application/json' \
    "$API/compute/status/$COMPUTE?limit=20" -d '{"state": ["completed", "failed"]}'
```

```json
[
  {
    "_links": {
      "self": {
        "href": "https://iri.example.org/api/v2/compute/status/8f0b46ed-fd21-550d-8412-c5d083384c7d/1234.0",
        "profile": "https://iri.science/profiles/compute/job",
        "type": "application/hal+json"
      }
    },
    "id": "1234.0",
    "status": {
      "exit_code": 0,
      "message": "Exited with code 0",
      "meta_data": {
        "cluster_id": 1234,
        "proc_id": 0,
        "schedd": "ap.example.org"
      },
      "state": "completed",
      "time": 1797101232
    }
  }
]
```

Query parameters: `offset`, `limit`, `historical=true` for jobs that finished more than `IRI_JOB_RECENT_WINDOW` ago, and `include_spec=true` to include each job's JobSpec.

## Cancel

```sh
curl -s -X DELETE -H "$AUTH" "$API/compute/cancel/$COMPUTE/1234.0"
```

The job is removed as `condor_rm` would remove it, and its state becomes `canceled`.

## Update

`PUT /compute/job/{resource_id}/{job_id}` takes the whole JobSpec again. On an AP, while the job is `queued` or `held`, it may change `attributes.duration`, `resources.memory` and the CPU counts. Any other change answers `501`; a job no longer queued answers `409`. On an HTCondor-CE every update answers `501`: the CE passes the job to the batch system as soon as it is submitted.

## How a JobSpec becomes an HTCondor job

Every JobSpec field is used, accepted and noted as ignored (listed in `meta_data.notes`), or refused. A field the deployment cannot honor at all is refused with `501`; a wrong value with `422`. Either way the error names the field.

| Field | Access Point | HTCondor-CE |
|---|---|---|
| `executable` | An absolute path is run on the execute node as it is. A relative path with a `/` is a file under `directory` on the AP, copied to the execute node. A bare name is looked up in the execute node's `PATH`. | Run on the batch node. |
| `arguments` | Passed as they are, without shell parsing. | Same. |
| `directory` | The job's initial directory on the AP. Files the job creates in its working directory on the execute node are copied back here when it exits. | The job's directory on the CE host's shared filesystem. |
| `stdin_path`, `stdout_path`, `stderr_path` | Files on the AP, relative to `directory`. | Same, on the shared filesystem. |
| `environment` | Set in the job's environment. | Same. |
| `inherit_environment` | Noted: the job gets the execute node's default environment plus `environment`. | Same. |
| `name` | The job's batch name. | Same. |
| `container.image` | Runs in the container universe. `volume_mounts`: `501`. | `501`. |
| `pre_launch`, `post_launch` | Run by a shell before and after the program, on the execute node. | Run by a shell before and after the program, in `directory`. |
| `launcher` | `501`: a job runs one process tree on one node. | `single`, `multiple`, `srun`, `mpirun`, `mpiexec`, or a command name. |
| `resources.node_count` | `1` or absent; more: `501`. | Passed to the batch system when the CE's routes allow it; otherwise `501`. |
| `resources.process_count`, `processes_per_node`, `cpu_cores_per_process` | Cores requested: processes per node × cores per process. | Total cores across the nodes. |
| `resources.gpu_cores_per_process` | GPUs requested. | Same. |
| `resources.memory` | Bytes, rounded up to MiB. | Same, per node. |
| `resources.exclusive_node_use` | Noted (the job shares the node), or `501` if the facility refuses it. | Whole nodes requested, or noted, or `501`, as the facility chooses. |
| `attributes.duration` | Seconds the job may run before it is stopped. | The batch job's time limit. |
| `attributes.queue_name` | One of the names the facility accepts. | The compute resource's own batch queue; each queue is its own compute resource. |
| `attributes.account` | One of your projects; recorded on the job for accounting. | The batch account (Slurm `-A`). |
| `attributes.reservation_id` | `501`. | `501`. |
| `attributes.custom_attributes` | Only the keys the facility allows, each stored in a job attribute it names. Another key: `422`. | Same. |

Every job also carries `IriJob = true` and its JobSpec, so `condor_q -constraint 'IriJob'` on the schedd shows the API's jobs.
