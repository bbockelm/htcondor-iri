# Resource IDs

Every ID the API publishes (the facility's, the site's, and each compute, filesystem and Pelican resource's) is kept in `ids.json` in `IRI_STATE_DIR`. Incidents, events, status overrides, jobs (their `IriResource` attribute) and clients name resources by these IDs.

## Where IDs come from

The first time the server or a command needs an ID that `ids.json` does not hold, it adds one: a UUID derived from `IRI_FACILITY_SHORT_NAME`, the resource's kind and its configured name. A deployment that started before `ids.json` existed keeps the IDs it published. From then on the IDs are read from the file, so changing `IRI_FACILITY_SHORT_NAME`, `IRI_FACILITY_NAME` or `IRI_SITE_NAME` changes no ID.

```json
{
	"version": 1,
	"ids": {
		"compute/pool": "376d8b97-be9d-50d5-af5b-66b1946b4f3e",
		"facility": "8f9c2a8e-6a43-5b6f-9d0e-0d7a3f1e2b4c",
		"filesystem/home": "b81a5901-cbb3-5e74-8e5a-8d262e604c45",
		"site": "4a1d7e52-93b0-5c8f-a6e1-2f5b8c9d0e17"
	}
}
```

The keys are `facility`, `site`, `compute/<name>`, `filesystem/<name>` and `service/pelican`, with names in lower case. `htcondor-iri config check` prints each ID and where it comes from. `config check` and `self-test` only read `ids.json`; the server writes it at start and on `condor_reconfig`, and so do the `incident`, `event`, `allocation` and `resource` commands. Back up `IRI_STATE_DIR` with the server's other state.

## Renaming a resource

To rename a compute resource or a filesystem, rename it in the configuration (`IRI_COMPUTE_RESOURCES` or `IRI_FILESYSTEMS`, and its other knobs), then give it the old name's ID before the server reads the new configuration:

```sh
sudo htcondor-iri resource rename compute/pool compute/cluster
sudo condor_reconfig -daemon IRI     # co-located; off-host, restart the server
```

`resource rename` refuses a new name that already has an ID: the server or a command saw the new configuration first and added one. `-replace` discards that ID. The rename is recorded in the server's audit journal as `app.iri.resource.rename`.

## Finding IDs nothing has

`htcondor-iri config check` and `htcondor-iri self-test` compare the IDs in effect with the resource IDs that stored incidents, events and status overrides name, and that jobs and filesystem tasks in the queue or finished in the last 30 days carry. Each ID no configured resource has is a warning, with the `resource rename` command or the configuration line that gives it back:

```
warning: resource id 376d8b97-be9d-50d5-af5b-66b1946b4f3e is named by 2 incidents, 2 events, 40 jobs, but no configured resource has it (ids.json keeps it for compute/pool, which is not configured)
  fix: htcondor-iri resource rename compute/pool compute/cluster
```

## Setting IDs in the configuration

A knob sets an ID, in place of `ids.json`: `IRI_FACILITY_ID`, `IRI_SITE_ID`, `IRI_COMPUTE_<name>_ID`, `IRI_FILESYSTEM_<name>_ID` and `IRI_SERVICE_PELICAN_ID`. Each is a UUID such as `376d8b97-be9d-50d5-af5b-66b1946b4f3e`, and no two IDs may be the same.

```
IRI_COMPUTE_cluster_ID = 376d8b97-be9d-50d5-af5b-66b1946b4f3e
```

Use them for a facility that assigns its own IDs, a rebuilt host whose `IRI_STATE_DIR` was lost, and replicas.

## Replicas

Servers that publish one facility must publish the same IDs: give them one `IRI_STATE_DIR` on shared storage that supports `flock`, or set every ID with the knobs above.
