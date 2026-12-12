# Admin actions

Administrators manage incidents, events, resource status and the service mode from three surfaces: the REST API, the CLI and the web interface. All three call one Go package, `internal/admin`, so each action is validated, stored and audited the same way whichever surface asked for it. [Admin actions](../operating/admin-actions.md) describes the behavior for operators.

## Operations

`admin.Operations` is the registry of state-changing admin operations. Each entry names the operation, its REST method and path, and its CLI command. The REST routes are built from it, the CLI's dispatch is checked against it, and the web interface's list of operations (`web/lib/adminOps.ts`) must match it; `TestAdminSymmetry` fails when an operation is missing from any surface.

| Operation | REST | CLI | Audit event type |
|---|---|---|---|
| `mode.set` | `PUT /api/v2/x-htcondor/admin/mode` | `htcondor-iri mode normal\|read-only\|maintenance` | `app.iri.mode` |
| `incident.open` | `POST /api/v2/x-htcondor/admin/incidents` | `htcondor-iri incident open` | `app.iri.incident` |
| `incident.update` | `PATCH /api/v2/x-htcondor/admin/incidents/{incident_id}` | `htcondor-iri incident update` | `app.iri.incident` |
| `incident.resolve` | `POST /api/v2/x-htcondor/admin/incidents/{incident_id}/resolve` | `htcondor-iri incident resolve` | `app.iri.incident` |
| `event.add` | `POST /api/v2/x-htcondor/admin/events` | `htcondor-iri event add` | `app.iri.event` |
| `resource-status.set` | `PUT /api/v2/x-htcondor/admin/resources/{resource_id}/status` | `htcondor-iri resource status` | `app.iri.resource.status` |
| `resource-status.clear` | `DELETE /api/v2/x-htcondor/admin/resources/{resource_id}/status` | `htcondor-iri resource clear` | `app.iri.resource.status` |

Reads need no admin operation: incidents and events are in the IRI `status` group, and `GET /api/v2/x-htcondor/service` (public, like the `status` group) answers the mode and the resource status overrides. `htcondor-iri mode show`, `incident list`, `event list` and `resource list` read the same tables.

Each operation:

- takes typed input (enumerations as strings, times as `time.Time`, resources by configured name or id) and validates it once, in the package, answering an `iri.Error` (422 naming the field, 404 for an unknown incident). The CLI prints the error's detail; the API answers it as a Problem;
- writes once: one transaction per htcondordb table it touches;
- records one audit event, success or failure, of the type above, with `Details.Via` naming the surface (`api`, `web` or `cli`) and `Details.Action` the action. Through the API, Actor is the caller's local account and the details carry the request id, provider, token issuer and subject, as job events do. A non-admin caller's attempt is recorded too, `denied` with reason `not_admin`.

## Service mode

| Mode | Reads | State-changing operations | Incident |
|---|---|---|---|
| `normal` | yes | yes | |
| `read-only` | yes | 503 | |
| `maintenance` | yes | 503 | one, opened on entry, resolved on leaving |

- State-changing operations: `launchJob`, `updateJob`, `cancelJob` (test jobs included), `deleteTask`, and the filesystem operations that change files: `chmod`, `chown`, `mkdir`, `symlink`, `rm`, `compress`, `extract`, `mv`, `cp`, `upload`. Filesystem reads (`ls`, `stat`, `file`, `head`, `view`, `tail`, `checksum`, `download`) and every other operation are served.
- The refusal is a 503 Problem whose detail gives the mode and the administrator's message, with `Retry-After`: the seconds until the until-time, or 300 when there is none. The handler checks the mode after authentication and before validation; the admin operations themselves are never refused, so a read-only server can be resumed through the API.
- A mode ends at its until-time. The mode that applies is computed at read time from the stored one and the clock (`admin.Effective`), so every process resumes at the until-time without a write. The first read of the table after it stores normal with a conditional replace of the `mode` ad (`store.ReplaceMode`, an htcondordb transaction: of two that replace the ad, the second to commit gets a conflict and writes nothing), resolves the maintenance incident at the until-time, and records one `app.iri.mode` event, action `expire`, `Via` `system`. A change set after the until-time and before that read first stores the end, then applies. `Retry-After` is the seconds until the until-time, so a client retrying then finds the service normal.
- A mode change reads the stored mode and the maintenance incident it needs, then replaces the mode ad conditionally on the one read (`store.ReplaceMode`; 409 when another writer changed it), then writes the incident. In one process, `SetMode` calls run one at a time.
- Entering `maintenance` opens a `planned` incident named "Maintenance" on every configured resource, status `degraded`, with the message as its description and the until-time as its end. Changing the message or until-time while in maintenance updates that incident. Leaving maintenance resolves it (`completed`, status `up`). The mode remembers the incident's id.

### Storage

The mode and the resource status overrides are ads in one htcondordb table, `iri_service`, owned by the server's identity like `iri_incidents` (`HTCONDORDB_TABLE_IRI_SERVICE_OWNER`): key `mode` (`MyType = "IriServiceMode"`: `Mode`, `Message`, `Until`, `Since`, `SetBy`, `IncidentId`) and keys `override:<resource id>` (`MyType = "IriStatusOverride"`: `ResourceId`, `Status`, `Reason`, `Since`, `SetBy`). With `IRI_STATUS_STORE = memory`, the same tables are held in the server's memory, and the CLI refuses to run (its changes would never reach the server).

Text the tables store (names, descriptions, the message, reasons) has its control characters turned into spaces: htcondordb takes ads in the old ClassAd syntax, whose strings cannot carry a line break.

`htcondor-iri self-test` checks each `HTCONDORDB_TABLE_IRI_<NAME>_OWNER` through the schedd's configuration (htcondordb runs on its host). htcondordb does not record which identity wrote an ad, so the server cannot refuse a mode ad written by another; the owner knob is what keeps other writers out.

### How processes learn of a change

Every server process sharing the database reads the `iri_service` table:

- once at start, before it serves (5 s at most; on failure it serves as `normal` and keeps trying);
- then at most every 3 seconds, when a request asks for the mode and the copy it has is older: the read runs in the background, one at a time, and the request is answered from the copy it has. A failed read keeps the last one.
- A change a process makes itself applies in that process at once. A background read begun before such a change is discarded (a generation count), so it cannot put the older mode back.
- On a reconfig that rebuilds the admin operations (new resources), the new ones start from the mode the old ones knew; with an in-memory store, the store carries over.

So a change made by another process, or by the CLI, applies within about 3 seconds of the next request. A read every few seconds is one small table query; htcondordb's watch would need a long-lived stream per process for the same answer.

## Resource status overrides

An override fixes a resource's `current_status` in the `status` group, replacing what its probe and events say, until it is cleared. It records no event: probes change `current_status` without events too. The reason is public, as incident descriptions are.

## REST

- The admin operations live under `/api/v2/x-htcondor/admin/`, the public mode under `/api/v2/x-htcondor/service`. The `iri` package serves operations outside the specification as `iri.Extension`s: it routes them, authenticates them like secured operations (401), refuses a caller the `Admins` check does not accept (403), applies the per-account limits and, for the admin operations, the write limit (429), and bounds the body. Each answers JSON, or a Problem for an error.
- `/openapi.json` lists them under the tag `x-htcondor`, with operationIds starting `x-htcondor-`. IRI's validator reports operations outside the official schema as extra and does not fail on them; `test/contract/unimplemented.txt` is unchanged.
- A token signed by a temporary test key is never an admin: `admin.IsAdmin` requires `Principal.TestKey` empty, and the `IRI_ADMINS` accounts are among those test tokens may not map to.
- Admin = the caller's local account is in `IRI_ADMINS`, whatever credential it presented: a token from a configured provider or a web session token. `IRI_ADMINS` replaces `IRI_WEB_ADMINS`, which is still read when `IRI_ADMINS` is not set, with a warning. The web interface shows its admin pages to the same accounts.

## CLI

The CLI calls the package directly against htcondordb, as the incident and event commands did, as `IRI_SERVICE_USER`. Its audit event is the one the package builds for every surface, sent to the running server through `IRI_RECORD_EVENT` (ADMINISTRATOR); the server records it with the authenticated cedar identity as Actor and sets `Via` to `cli`. A CLI change works while the server is down; its audit event is then lost, and the command says so.

The alternative, a cedar command that runs the operation inside the server, would record the event in-process but needs the server running for every change, including setting maintenance before the server starts.

## Web interface

- `/admin/status`: the service mode with a switch that asks for confirmation, incidents (list, open, update, resolve), events (list, add) and resource status (set, clear). Every change and every list is a call to the API with the session token. Each control carries `data-admin-op` with its operation's name.
- Every page shows a banner while the mode is `read-only` or `maintenance`, from `GET /api/v2/x-htcondor/service`, read at page load and every 30 seconds.
- The live-update stream is not used for these pages: it carries the activity tables' watch. The admin page reads again after each change it makes.

## Tests

- `internal/admin`: each operation's validation, writes and audit event; the mode's transitions and its incident; the cache's refresh; two services over one database.
- `iri`: extensions (401, 403 with the refusal recorded, 429 write limit, routing, the document); the write gate on every operation of the specification (refused exactly for the state-changing ones, with `Retry-After`).
- `store`: the service table's round trip; an unknown stored mode reads as `read-only`.
- `cmd/htcondor-iri`: the CLI commands; the REST authorization through the server's handler; persistence across a rebuilt server; `TestAdminSymmetry`.
- Tier 1 (`test/integration/admin`): REST and CLI end to end against htcondordb, a second server process seeing the mode.
- Playwright: the admin flows, a non-admin seeing no controls and getting 403 from the API, the banner.
