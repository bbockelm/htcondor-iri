# Client tools

Any IRI v2 client works with Example Facility. The examples on these pages assume a token in `~/.iri-token` (see [Getting a token](tokens.md)).

## AmSC toolkit (amscrot-py)

The [AmSC toolkit](https://github.com/doe-iri/iri-facility-api-toolkit) discovers resources, submits jobs, waits for them and fetches their output across IRI facilities.

```sh
pip install amscrot-py
```

Add a profile for this facility to `~/.amscrot/credentials.yml`. `api_endpoint` is the server's URL without `/api/v2`:

```yaml
example-facility:
  client_type: AMSC_IRI
  api_endpoint: https://iri.example.org
  api_key: <your token>
```

Then:

```python
from amscrot.client.client import Client
from amscrot.client.job import Job, JobSpec, JobType, JobServiceType

client = Client(create_service_clients=True)
svc = client.get_service_client("example-facility")

compute_id = next(iter(svc.discover().by_type("compute"))).data["id"]

spec = JobSpec(
    executable="/bin/bash",
    arguments=["-lc", "hostname; date"],
    resources={"node_count": 1, "cpu_cores_per_process": 1, "memory": 1073741824,
               "exclusive_node_use": False},
    attributes={
        "directory": "/home/alice/iri",
        "stdout_path": "/home/alice/iri/hello.out",
        "duration": 600,
        "queue_name": "default",
        "account": "physics-lab",
    },
)
job = Job(name="hello", type=JobType.COMPUTE, resource_id=compute_id,
          service_type=JobServiceType.BATCH, service_client=svc, job_spec=spec)

session = client.create_session("hello")
session.add_job(job)
session.apply()
print(session.wait(timeout=600, interval=5))
print(session.fetch_output_files(jobs=[job]))
session.destroy()
```

`fetch_output_files` downloads `stdout_path` through a filesystem `download` task. The toolkit picks the filesystem resource whose name contains `home`, else the first one that is up, so `stdout_path` must lie under that resource's root.

## Generated Python client (amsc-iri-v2)

`amsc-iri-v2` is the Python client generated from the IRI v2 OpenAPI document. It has one method per operation and parses every response into a model.

```sh
pip install amsc-iri-v2
```

```python
import os
import amsc_iri_v2 as iri

cfg = iri.Configuration(host="https://iri.example.org",
                        access_token=open(os.path.expanduser("~/.iri-token")).read().strip())
with iri.ApiClient(cfg) as api:
    compute = iri.ComputeApi(api)
    resource = compute.get_compute_resources()[0]
    job = compute.launch_job(resource.id, iri.JobSpec.from_dict({
        "executable": "/bin/hostname",
        "directory": "/home/alice/iri",
        "stdout_path": "hostname.out",
        "resources": {"exclusive_node_use": False},
        "attributes": {"duration": 600, "account": "physics-lab"},
    }))
    print(compute.get_job(resource.id, job.id).status.state)

    fs = iri.FilesystemApi(api)
    home = fs.get_filesystem_resources()[0]
    task = fs.ls(home.id, iri.PostLsRequest(path="/home/alice/iri"))
    print(iri.TaskApi(api).get_task(task.task_id).status)
```

`host` is the server's URL without `/api/v2`. A filesystem operation returns a task; poll `get_task` until its status is `completed`, `failed` or `canceled` ([Filesystem tasks](filesystem.md)).

## IRI validator

The IRI subcommittee's validator checks a server against the official OpenAPI document. It submits jobs and filesystem tasks as you, so point it at a test account.

```sh
git clone https://github.com/doe-iri/iri-facility-api-docs
cd iri-facility-api-docs/verification
./bootstrap.sh
IRI_API_TOKEN=$(cat ~/.iri-token) .venv/bin/python site-validation.py \
    --official-schema ../specification-v2/openapi/all_spec_v2.yaml \
    --sites https://iri.example.org
```

It exits 0 whatever it finds; the reports are in `output/`. From a checkout of htcondor-iri, `make conformance IRI_BASE_URL=https://iri.example.org` does the same at the specification version the server is built from, with the token in `IRI_API_TOKEN`.

## curl

The other pages show each operation with curl and [jq](https://jqlang.org/). They use:

```sh
API=https://iri.example.org/api/v2
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
AUTH=@$HOME/.iri-auth
```

`curl -H "$AUTH"` reads the header from `~/.iri-auth` (curl 7.55 or later), and `printf` is a shell builtin, so the token is in no command line that `ps` shows to other users.

Each request is followed by a sample of its response body. In the samples, `_links` shows only `self`, and long lists show only their first entries.
