# Overview and concepts

Example Facility serves the [IRI Facility API v2](https://github.com/doe-iri/iri-facility-api-docs) at:

```
https://iri.example.org/api/v2
```

The API's OpenAPI document is at `https://iri.example.org/api/v2/openapi.json` (also `/openapi.json`). It is the official IRI v2 document with this deployment's server URL and security scheme, and without the operations this deployment does not implement.

Behind the API is one HTCondor schedd, on `ap.example.org`. It is either an HTCondor Access Point (AP), whose jobs run in the HTCondor pool behind it, or an HTCondor-CE, whose jobs pass to a batch system such as Slurm.

## Groups

| Group | Paths | Token |
|---|---|---|
| facility | `/facility`, `/facility/sites` | not needed |
| status | `/status/resources`, `/status/incidents`, `/status/events` | not needed |
| compute | `/compute/resources` | not needed |
| compute | `/compute/job`, `/compute/status`, `/compute/cancel` | required |
| filesystem | `/filesystem/resources` | not needed |
| filesystem | `/filesystem/<operation>/{resource_id}` | required |
| task | `/task`, `/task/{task_id}` | required |
| storage | `/storage/locations`, `/storage/access-endpoints` | required |
| account | `/account/capabilities` | not needed |
| account | `/account/whoami`, `/account/projects` and below | required |

An operation the deployment does not implement answers `501 Not Implemented`. See [Limits and errors](errors.md).

## Facility and site

`GET /facility` names the facility and its support URL. `GET /facility/sites` lists its one site with its location.

```sh
curl -s https://iri.example.org/api/v2/facility
```

## Resources

`GET /status/resources` lists every resource with its id, type and current status. The ids are UUIDs that stay the same across restarts and reinstalls.

| Resource | On an AP | On a CE |
|---|---|---|
| Compute | One: the pool behind the AP | One per batch queue the CE routes to |
| Filesystem | One per directory tree the facility exposes, such as `/home` | Same, on the CE host's mounts |
| Data transfer | A Pelican or OSDF federation, when the facility names one | Same |

```sh
curl -s https://iri.example.org/api/v2/status/resources
```

```json
[
  {
    "_links": {
      "self": {
        "href": "https://iri.example.org/api/v2/status/resources/8f0b46ed-fd21-550d-8412-c5d083384c7d",
        "profile": "https://iri.science/profiles/status/resource",
        "type": "application/hal+json"
      }
    },
    "attributes": {
      "schema_version": "1.0.0",
      "system_capabilities": [
        "urn:doe-iri:compute:system-capability:batch-scheduling"
      ]
    },
    "capability_uris": [
      "https://iri.example.org/api/v2/account/capabilities/99a6020d-f34d-5f8d-8897-40054aa9f168"
    ],
    "current_status": "up",
    "description": "The HTCondor pool behind ap.example.org",
    "group": "compute",
    "id": "8f0b46ed-fd21-550d-8412-c5d083384c7d",
    "last_modified": "2026-12-12T18:46:52.768162Z",
    "name": "pool",
    "resource_type": "urn:doe-iri:resource:compute:system",
    "self_uri": "https://iri.example.org/api/v2/status/resources/8f0b46ed-fd21-550d-8412-c5d083384c7d",
    "site_uri": "https://iri.example.org/api/v2/facility/sites/b96ee11a-a30b-50df-9332-a7b0f7793e78",
    "supported_endpoints": [
      "compute"
    ]
  }
]
```

`GET /compute/resources` and `POST /filesystem/resources` list only the resources of their kind. Every path a job or filesystem operation names must lie under one of the filesystem resources' roots.

## Status, incidents and events

A resource's `current_status` is `up`, `degraded`, `down` or `unknown`. The compute resource is `down` while the schedd does not answer. A server on the schedd's host also checks each filesystem root, which is `down` while it does not answer.

Operators record outages and maintenance as incidents (`GET /status/incidents`), each with events (`GET /status/events`) that change resources' status, and can fix a resource's `current_status` until they clear it. While the schedd cannot be reached the server reports an incident of its own. The status group never names users, projects or jobs.

The facility can also make the whole service read-only, or put it in maintenance: reads go on, and changes answer `503` ([Read-only and maintenance](errors.md#read-only-and-maintenance)).

## Identity

Every operation that needs a token runs as one local account on the schedd's host: the account the facility maps your token to (see [Getting a token](tokens.md)). Jobs belong to that account, filesystem operations run as that account with its file permissions, and you see only that account's jobs and tasks. `GET /account/whoami` shows who you are here.

## Accounts and projects

- `GET /account/projects`: the projects you may charge. A job names one in `attributes.account`.
- `GET /account/capabilities`: what an allocation is for, such as time on the compute resource.
- `GET /account/projects/{project_id}/project_allocations`: a project's allocation, in node-hours, and its usage. A project with no allocation configured has none listed.

```sh
curl -s -H @$HOME/.iri-auth https://iri.example.org/api/v2/account/projects
```

```json
[
  {
    "description": "Jobs whose ProjectName is \"climate-model\".",
    "id": "climate-model",
    "last_modified": "2026-12-12T18:46:52Z",
    "name": "climate-model",
    "self_uri": "https://iri.example.org/api/v2/account/projects/climate-model",
    "user_ids": [
      "alice"
    ]
  },
  {
    "description": "Jobs whose ProjectName is \"physics-lab\".",
    "id": "physics-lab",
    "last_modified": "2026-12-12T18:46:52Z",
    "name": "physics-lab",
    "self_uri": "https://iri.example.org/api/v2/account/projects/physics-lab",
    "user_ids": [
      "alice"
    ]
  }
]
```

`~/.iri-auth` holds the token's header ([Getting a token](tokens.md#check-the-token)).

## Jobs

`POST /compute/job/{resource_id}` submits a JobSpec. The job is an HTCondor job owned by your account, and its id is `<cluster>.<proc>` (for example `1234.0`). Its state is one of `queued`, `held`, `active`, `completed`, `failed` or `canceled`. See [Jobs](jobs.md).

## Filesystem tasks

Each filesystem operation (`ls`, `upload`, `download` and the others) returns a task id at once. The operation runs as a short HTCondor job on the schedd's host, as your account, and `GET /task/{task_id}` returns its status and, when it is done, its result. See [Filesystem tasks](filesystem.md).

## Storage

`GET /storage/locations/{resource_id}` gives a filesystem resource's location for your account, such as `/home/alice`. The deployment publishes no storage access endpoints.
