# Admin actions

Administrators set the service mode, manage incidents and events, and override resource status. Each action is offered by the API, the CLI and the web interface's admin page, validated the same way, and recorded in the server's audit journal with the surface it came from.

## Administrators

The accounts in `IRI_ADMINS` are administrators: a caller whose token maps to one of these local accounts may use the admin operations of the API, whatever provider issued the token, and sees the admin pages of the web interface.

```
IRI_ADMINS = alice ops
```

`IRI_WEB_ADMINS`, its former name, is read when `IRI_ADMINS` is not set, with a warning.

A token signed by a temporary test key (`htcondor-iri test-token`, [Self-test](self-test.md#test-tokens)) never has admin rights: test tokens may not map to an `IRI_ADMINS` account, and the admin operations refuse one that does. The audit event of a refused one carries `Details.TestKey`.

The CLI needs no entry in `IRI_ADMINS`: it writes as the server's own identity, so it runs as root on the server's host (co-located), or as `htcondor-iri` off-host, as the [incident commands](incidents.md) do.

## Service mode

| Mode | Reads | Changes |
|---|---|---|
| `normal` | served | served |
| `read-only` | served | `503` with `Retry-After` |
| `maintenance` | served | `503` with `Retry-After`; an incident named "Maintenance" covers every resource while it lasts ([below](#maintenance)) |

The changes refused are job submits, updates and cancels (test jobs included), task deletes, and the filesystem operations that change files: `chmod`, `chown`, `mkdir`, `symlink`, `rm`, `compress`, `extract`, `mv`, `cp` and `upload`. Users see what the refusal looks like in [Read-only and maintenance](../using/errors.md#read-only-and-maintenance). The admin operations are never refused.

```sh
sudo htcondor-iri mode read-only -message "Moving the spool" -until +2h
sudo htcondor-iri mode maintenance -message "Kernel upgrades" -until 2026-12-01T18:00:00Z
sudo htcondor-iri mode normal
sudo htcondor-iri mode show            # -json for JSON
```

- `-message` is shown to users in the web interface's banner and in every refusal.
- `-until` (`+duration` or RFC 3339) ends the mode by itself at that time: the service is normal again and, from maintenance, its incident is resolved with that time as its end. Refusals carry the seconds until then in `Retry-After`. Without `-until`, `Retry-After` is 300 and the mode lasts until an administrator changes it.
- Every server computes the mode from the stored until-time, so they all resume at that time, without waiting for each other. The first server to read the table after it stores the end, resolves the incident and records one audit event (`app.iri.mode`, action `expire`, `Via` `system`); the others find it done. A server reads the table at least every 30 seconds, so the end is stored within about 30 seconds of the until-time even with no request. `mode show` shows the mode as it applies now.
- The mode is kept in htcondordb's `iri_service` table, so it survives restarts. Only the server's identity may write it once `HTCONDORDB_TABLE_IRI_SERVICE_OWNER` is set on htcondordb's host; the package's `60-htcondor-iri.conf` sets it, and a host configured by hand needs the line ([Upgrading](#upgrading)). `htcondor-iri self-test` checks every `iri_*` table's owner. Every server sharing that htcondordb applies a change within a few seconds.

### Maintenance

- Entering maintenance opens a `planned` incident named "Maintenance" on every configured resource, status `degraded`, with the message as its description and the until-time as its end. While it lasts, those resources' `current_status` is `degraded`.
- A new message or until-time in maintenance updates that incident. Leaving maintenance, by hand or at the until-time, resolves it (`completed`, status `up`).
- The mode is stored first, then the incident. If the incident cannot be stored, the mode stands and the change answers `503` saying so (audit reason `incident_not_stored`). If the incident cannot be read when the change needs it, nothing is written. An incident deleted from the table is opened again on the next change into maintenance.
- Maintenance refuses the same changes as read-only. Filesystem reads (`ls`, `stat`, `view`, `download` and the others) are still served: each runs as a task job, so they need the schedd to answer.

### When htcondordb cannot be read

- A server that cannot read the mode at start serves as `normal` until it can: a stored `read-only` or `maintenance` mode is not applied in that time. It logs `the service mode cannot be read at start; serving as normal until it can`, and reads again with the next requests and at least every 30 seconds.
- A server that read the mode before keeps the last one read while htcondordb is out of reach, across a `condor_reconfig` too.
- A server that could not reach htcondordb at all when it started keeps incidents, events and the mode in its own memory until it restarts, and logs `htcondordb unavailable for incidents, events and the service mode; keeping them in memory`. The CLI still writes htcondordb, which that server does not read: restart the server once htcondordb is back, or use the API or the web interface, which act on the server's memory.
- A stored mode this version does not know (written by a newer one) is treated as `read-only`.
- `GET /api/v2/x-htcondor/service` answers the mode, its message and until-time, and the resource status overrides, to anyone.

## Upgrading

The table `iri_service` is new in this release. On htcondordb's host (the schedd's), if its configuration does not come from this release's package, add the owner line beside the others and run `condor_reconfig` (`condor_ce_reconfig` on a CE), with the server's identity (`IRI_SERVICE_USER`: `condor` co-located, `htcondor-iri` off-host):

```
HTCONDORDB_TABLE_IRI_SERVICE_OWNER = condor@$(UID_DOMAIN)
```

Until it is set, any peer with `WRITE` authorization at htcondordb can change the service mode and the resource status overrides. `htcondor-iri self-test` fails `htcondordb/table-owners` and prints the lines to add.

## Incidents and events

[Incidents and events](incidents.md) describes the commands and their flags. The API and the web interface take the same fields.

## Resource status

An override fixes a resource's `current_status` in the `status` group, whatever its probe and events say, until it is cleared. Its reason is public.

```sh
sudo htcondor-iri resource status pool down -reason "Drained for the upgrade"
sudo htcondor-iri resource clear pool
sudo htcondor-iri resource list        # every resource and its override; -json for JSON
```

## API

The admin operations are under `/api/v2/x-htcondor/admin/`, for the accounts in `IRI_ADMINS`: `401` without a token, `403` for any other account. They count toward the account's request and write limits like job submits. The server's OpenAPI document lists them under the tag `x-htcondor`.

| Action | Request |
|---|---|
| Set the mode | `PUT /api/v2/x-htcondor/admin/mode` `{"mode": "read-only", "message": "...", "until": "2026-12-01T18:00:00Z"}` |
| Open an incident | `POST /api/v2/x-htcondor/admin/incidents` `{"name": "...", "resources": ["pool"], "status": "down", "type": "unplanned", "description": "...", "start": "...", "end": "..."}` |
| Change an incident | `PATCH /api/v2/x-htcondor/admin/incidents/{incident_id}` with the fields to change; `"end": null` makes it open-ended |
| Resolve an incident | `POST /api/v2/x-htcondor/admin/incidents/{incident_id}/resolve` `{"resolution": "completed", "status": "up"}` (both optional) |
| Record an event | `POST /api/v2/x-htcondor/admin/events` `{"resource": "pool", "status": "degraded", "incident_id": "...", "description": "..."}` |
| Override a resource's status | `PUT /api/v2/x-htcondor/admin/resources/{resource_id}/status` `{"status": "down", "reason": "..."}` |
| Clear the override | `DELETE /api/v2/x-htcondor/admin/resources/{resource_id}/status` |

Resources are named by configured name or id; times are RFC 3339. A refused value answers `422` naming the field, an unknown incident `404`, and htcondordb out of reach `503`. A mode change answers `409` when another server or the CLI changed the mode after this one read it; nothing is written, and the change can be sent again. The incident and event operations answer the stored record; the mode and resource operations answer the body of `GET /api/v2/x-htcondor/service`.

```sh
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
curl -s -X PUT -H @$HOME/.iri-auth -H 'Content-Type: application/json' \
    -d '{"mode": "read-only", "message": "Moving the spool"}' \
    https://iri.example.org/api/v2/x-htcondor/admin/mode
```

## Web interface

The admin overview links to **Service mode, incidents and resource status**: a mode switch that asks for confirmation, the incidents with their update and resolve controls and a form to open one, the events with a form to record one, and each resource's status with override and clear. The page calls the API above with the logged-in administrator's session token. Every page shows a banner while the service is read-only or in maintenance.

## Audit

Each action, done, refused or failed, is one event in the server's audit journal:

| Type | Actions |
|---|---|
| `app.iri.mode` | `set`, and `expire` when the until-time ends a mode (`Via` `system`); Subject is the new mode |
| `app.iri.incident` | `open`, `update`, `resolve`; Subject is the incident |
| `app.iri.event` | `add`; Subject is the event |
| `app.iri.resource.status` | `set`, `clear`; Subject is the resource |

`Details.Via` names the surface: `api`, `web` or `cli`, or `system` for a change the server makes by itself. A CLI command run after an until-time and before any server stored its end stores it itself; the server records that event with `Via` `cli`. Through the API and the web interface, Actor is the caller's local account. The CLI sends its event to the running server, which records the identity it authenticated as Actor and the account the command ran as as OnBehalfOf; when the server is not running, the change is made and the command says the event was not recorded. A caller outside `IRI_ADMINS` is recorded as `denied`, reason `not_admin`.
