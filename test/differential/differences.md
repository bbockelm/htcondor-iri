# Triaged response-shape differences: htcondor-iri vs. the reference implementation

`diff.py` compares the shapes (status, key set, value types, selected headers)
of each recorded operation between our server and the IRI reference
implementation with the demo adapter, for the same client run. Every
difference must match a row below or the run fails.

Format: one table row per entry. The first cell is a glob (`fnmatch`,
case-sensitive) over the difference id printed by `diff.py`, in backticks; the
second is the triage; the third is free text.

- `ours`: our bug, to be fixed (allowed for now; `--fail-on-triage ours` makes it fail).
- `upstream`: a reference/demo-adapter bug, reported to doe-iri.
- `intentional`: a deliberate difference, with the reason.

Difference ids:

    <group> only-in-ours | only-in-reference
    <group> status <ours> != <reference>
    <group> <status> key-missing <path>          the reference has the key, we do not
    <group> <status> key-extra <path>            we have the key, the reference does not
    <group> <status> type <path> <ours> != <reference>
    <group> <status> header <name> <ours> != <reference>

`<group>` is the operationId, or the runner's step label (the generated
client labels each call with its operationId). Example row (indented here so
it is not an entry):

    | `getJob 200 type $.status.exit_code integer|null != integer` | intentional | exit_code is null until the job ends |

| Difference (glob) | Triage | Note |
|---|---|---|
| `GET /api/v2/openapi.json 200 *` | intentional | We serve the pinned official document (dd6be30) without the unimplemented operations; the reference serves its own FastAPI-generated document, which differs from the official one (e.g. `_links` on Capability/Event/Facility/Incident/Site, no HAL schemas) |
| `* key-extra *_links` | intentional | HAL `_links` on Job, Task and TaskSubmitResponse are in the official schema; the reference omits them |
| `getTask* key-extra *command` | intentional | Task.command is in the official schema; the reference omits it |
| `getTasks 200 key-extra *command` | intentional | As above |
| `* key-extra *.status.meta_data.*` | intentional | meta_data is free-form; ours carries cluster_id, proc_id, schedd, notes, hold_reason_code |
| `* key-missing *.status.meta_data.account` | intentional | The account is the job's ProjectName; not echoed in meta_data |
| `* key-missing *.status.exit_code` | intentional | exit_code (optional, nullable) is omitted until the job has one; the reference sends null |
| `* type *.status.time integer != number` | intentional | Both JSON numbers (schema: number); ours is whole seconds |
| `* type *.allocation integer != number` | intentional | Both JSON numbers; ours happen to be whole |
| `* type *.usage integer != number` | intentional | Both JSON numbers |
| `* key-extra *.entries*.attributes` | intentional | Allocation entries carry jobs and core_hours |
| `whoami 200 key-extra $.attributes` | intentional | whoami reports provider, issuer, subject, project |
| `getCapabilit* key-extra *` | intentional | Our capabilities carry description and last_modified |
| `getCapability 200 type $.* string != null` | intentional | The reference leaves description and last_modified null |
| `* key-missing *.attributes.*` | intentional | Resource attributes: we publish only what HTCondor knows (no vendor, product, mount_path, container_runtimes, ...); the demo adapter's values are invented |
| `* key-extra *.attributes.tier` | intentional | The storage tier URN from the filesystem's logical name |
| `getFilesystemResources 200 key-missing $[]._links.iri:has-capability` | intentional | A resource links the capabilities in its kind's units: the compute resource links the compute (node-hours) capability; there is no storage capability, so filesystem resources link none |
| `* key-missing *._links.iri:hosted-on` | intentional | Relation the reference derives from its invented topology; nothing in an AP's configuration says it |
| `* key-missing *._links.iri:mounted-on` | intentional | As above |
| `* key-missing *._links.iri:has-mount` | intentional | As above |
| `* key-missing *._links.iri:accesses-mount` | intentional | As above |
| `* key-missing *._links.iri:provides-filesystem` | intentional | As above |
| `* key-missing *._links.iri:change-file-owner` | intentional | chown is not implemented (501), so not advertised |
| `* key-extra *._links.iri:get-storage-access-endpoints` | intentional | Filesystem resources are also storage resources here; the storage operations are linked |
| `* key-extra *._links.iri:resolve-storage-locations` | intentional | As above |
| `chown status 501 != 200` | intentional | chown is declared unimplemented: a task job runs as the user, who cannot change ownership |
| `getTask:chown only-in-reference` | intentional | No chown task (501) |
| `getFacility 200 key-missing $.description` | intentional | Optional; omitted when not configured |
| `getSite* key-missing *` | intentional | Optional site fields (description, short_name, latitude, longitude) are omitted when not configured |
| `getStorageLocations 200 type *.filesystem null != string` | intentional | null unless IRI_FILESYSTEM_<name>_TYPE is set |
| `getStorageLocations 200 type *.performance_tier null != string` | intentional | We have no performance tier to report |
| `getStorageLocations 200 type *.purge_policy_days integer != null` | intentional | Set by IRI_FILESYSTEM_<name>_PURGE_DAYS in the test configuration |
| `cancelJob 204 header content-type None != application/json` | upstream | The reference labels an empty 204 as application/json |
| `getTask:symlink 200 type $.result.output.link_target string != null` | upstream | The demo adapter returns a null link_target for a symlink it created |
| `getTask* type $.result.output * != string` | intentional | Task.result is an object (schema); ours carries structured output (ls entries, stat) where the demo adapter stringifies it |
