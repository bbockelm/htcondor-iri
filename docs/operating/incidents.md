# Incidents and events

The public `status` group shows each resource's current status, the incidents that affect resources (outages, maintenance), and the events that change a resource's status. Operators record them with the `htcondor-iri incident` and `event` commands, or through the API and the web interface's admin page ([Admin actions](admin-actions.md)); they are stored in htcondordb ([htcondordb](htcondordb.md)) and appear in the API at once.

The commands write as the server's own identity (`IRI_SERVICE_USER`), the owner of htcondordb's `iri_incidents` and `iri_events` tables. Run them on the host the server runs on: co-located as root, where they sign that identity's IDTOKEN with the host's signing key; off-host as `htcondor-iri` with `CONDOR_CONFIG=/etc/htcondor-iri/condor_config` ([Commands](offhost.md#commands)), where they use the issuer's keystore. Each takes `-config FILE` to read another configuration than `CONDOR_CONFIG`.

Resources are named by their configured name (`pool`, `home`) or by id. Times are `now`, an offset such as `+2h` or `-30m`, or an RFC 3339 time.

## Incidents

```sh
# An outage of the pool, starting now; prints the incident's id.
sudo htcondor-iri incident open -name "Schedd outage" \
    -description "The schedd is down for repairs." -resource pool -status down

# Planned maintenance tomorrow, affecting two resources.
sudo htcondor-iri incident open -type planned -name "Storage maintenance" \
    -resource home -resource staging -status down -start +24h -end +28h

sudo htcondor-iri incident update <id> -status degraded -description "Partly back."
sudo htcondor-iri incident resolve <id>
sudo htcondor-iri incident list          # -all includes finished ones; -json for JSON
```

| Flag | `open` | `update` | `resolve` |
|---|---|---|---|
| `-name` | required | new name | |
| `-description` | what is happening | new description | |
| `-type` | `planned`, `unplanned` (default) or `reservation` | new type | |
| `-resource` | affected resource, repeatable; required | replaces the list | |
| `-status` | the resources' status: `down` (default), `degraded`, `up` or `unknown` | new status, recorded as an event for each resource | the status once resolved, default `up` |
| `-resolution` | `pending` or `unresolved` | `pending`, `unresolved` or `extended` | `completed` (default) or `cancelled` |
| `-start` | default `now` | new start | |
| `-end` | expected end; default open-ended | new expected end, or `none` | default `now` |

A planned incident that starts later is `pending` until it starts, unless `-resolution` says otherwise.

## Events

An event records a status change of one resource, on its own or as part of an incident:

```sh
sudo htcondor-iri event add -resource pool -status degraded -incident <id> \
    -description "Half the execute nodes are back."
sudo htcondor-iri event list -incident <id>     # or -resource pool; -json for JSON
```

## Generated incidents

While the schedd does not answer, the server reports an incident of its own for the compute resource and marks it `down`. It ends when the schedd answers again. It names no user, project or job.
